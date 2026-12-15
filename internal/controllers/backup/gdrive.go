package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/testhooks"
)

// Google endpoints (overridable in tests).
const (
	GoogleOAuthBase = "https://oauth2.googleapis.com"
	GoogleDriveBase = "https://www.googleapis.com"
	// DriveScope lets hearthctl see and change only the files it created.
	DriveScope = "https://www.googleapis.com/auth/drive.file"
)

func oauthBase() string {
	if v := testhooks.Getenv("HEARTHCTL_GOOGLE_OAUTH_BASE"); v != "" {
		return v
	}
	return GoogleOAuthBase
}

func driveBase() string {
	if v := testhooks.Getenv("HEARTHCTL_GDRIVE_API_BASE"); v != "" {
		return v
	}
	return GoogleDriveBase
}

// GDriveCredentials is the stored secret (`hearthctl auth gdrive`).
type GDriveCredentials struct {
	ClientID     string `json:"clientID"`
	ClientSecret string `json:"clientSecret"`
	RefreshToken string `json:"refreshToken"`
}

// gdriveChunk is the resumable upload chunk (a multiple of 256 KiB).
const gdriveChunk = 1 << 20

type gdriveDriver struct {
	creds  GDriveCredentials
	folder string
	oauth  string
	api    string
	http   *http.Client

	mu       sync.Mutex
	token    string
	expires  time.Time
	folderID string
}

func newGDriveDriver(d GDriveDest, secret []byte, hc *http.Client) (*gdriveDriver, error) {
	var c GDriveCredentials
	if err := json.Unmarshal(secret, &c); err != nil || c.RefreshToken == "" || c.ClientID == "" {
		return nil, errors.New("gdrive credentials secret is not what `hearthctl auth gdrive` stores")
	}
	return &gdriveDriver{creds: c, folder: d.Folder, oauth: oauthBase(), api: driveBase(), http: hc}, nil
}

func (g *gdriveDriver) Describe() string { return "gdrive:" + g.folder }

// gError is a Google API error.
type gError struct {
	Status  int
	Message string
}

func (e *gError) Error() string {
	return fmt.Sprintf("google drive: %s (HTTP %d)", e.Message, e.Status)
}

func readGError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var r struct {
		Error            json.RawMessage `json:"error"`
		ErrorDescription string          `json:"error_description"`
	}
	msg := http.StatusText(resp.StatusCode)
	if json.Unmarshal(data, &r) == nil {
		var obj struct {
			Message string `json:"message"`
		}
		var s string
		switch {
		case json.Unmarshal(r.Error, &obj) == nil && obj.Message != "":
			msg = obj.Message
		case json.Unmarshal(r.Error, &s) == nil && s != "":
			msg = s
			if r.ErrorDescription != "" {
				msg += ": " + r.ErrorDescription
			}
		}
	}
	return &gError{Status: resp.StatusCode, Message: msg}
}

// accessToken refreshes the OAuth access token when needed.
func (g *gdriveDriver) accessToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Until(g.expires) > time.Minute {
		return g.token, nil
	}
	form := url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {g.creds.RefreshToken},
		"client_id": {g.creds.ClientID}, "client_secret": {g.creds.ClientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.oauth+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("refresh google token (run `hearthctl auth gdrive` again if it was revoked): %w", readGError(resp))
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&t); err != nil || t.AccessToken == "" {
		return "", errors.New("google token response without access_token")
	}
	g.token, g.expires = t.AccessToken, time.Now().Add(time.Duration(t.ExpiresIn)*time.Second)
	return g.token, nil
}

func (g *gdriveDriver) request(ctx context.Context, method, u string, body io.Reader, hdr map[string]string) (*http.Response, error) {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return g.http.Do(req)
}

func (g *gdriveDriver) jsonCall(ctx context.Context, method, u string, in, out any) error {
	var body io.Reader
	hdr := map[string]string{}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, hdr["Content-Type"] = bytes.NewReader(b), "application/json"
	}
	resp, err := g.request(ctx, method, u, body, hdr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return readGError(resp)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
	}
	return nil
}

// folderIDFor finds (or creates) the backup folder. With the drive.file
// scope only folders hearthctl created are visible.
func (g *gdriveDriver) folderIDFor(ctx context.Context) (string, error) {
	g.mu.Lock()
	id := g.folderID
	g.mu.Unlock()
	if id != "" {
		return id, nil
	}
	q := fmt.Sprintf("name = '%s' and mimeType = 'application/vnd.google-apps.folder' and trashed = false", g.folder)
	var res struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	if err := g.jsonCall(ctx, http.MethodGet, g.api+"/drive/v3/files?"+url.Values{"q": {q}, "fields": {"files(id)"}, "spaces": {"drive"}}.Encode(), nil, &res); err != nil {
		return "", err
	}
	if len(res.Files) > 0 {
		id = res.Files[0].ID
	} else {
		var f struct {
			ID string `json:"id"`
		}
		if err := g.jsonCall(ctx, http.MethodPost, g.api+"/drive/v3/files?fields=id",
			map[string]any{"name": g.folder, "mimeType": "application/vnd.google-apps.folder"}, &f); err != nil {
			return "", err
		}
		id = f.ID
	}
	g.mu.Lock()
	g.folderID = id
	g.mu.Unlock()
	return id, nil
}

// Put uploads with a resumable session, one chunk in memory at a time.
func (g *gdriveDriver) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	folder, err := g.folderIDFor(ctx)
	if err != nil {
		return 0, err
	}
	meta, _ := json.Marshal(map[string]any{"name": name, "parents": []string{folder}})
	resp, err := g.request(ctx, http.MethodPost, g.api+"/upload/drive/v3/files?uploadType=resumable&fields=id,size",
		bytes.NewReader(meta), map[string]string{"Content-Type": "application/json; charset=UTF-8", "X-Upload-Content-Type": "application/octet-stream"})
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	session := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusOK || session == "" {
		return 0, &gError{Status: resp.StatusCode, Message: "could not start an upload"}
	}
	buf := make([]byte, gdriveChunk)
	var off int64
	for {
		n, rerr := readChunk(r, buf)
		if rerr != nil && rerr != io.EOF {
			g.cancel(session)
			return off, rerr
		}
		last := rerr == io.EOF
		total := "*"
		if last {
			total = strconv.FormatInt(off+int64(n), 10)
		}
		rng := "bytes */" + total // an empty last chunk
		if n > 0 {
			rng = fmt.Sprintf("bytes %d-%d/%s", off, off+int64(n)-1, total)
		}
		resp, err := g.request(ctx, http.MethodPut, session, bytes.NewReader(buf[:n]), map[string]string{"Content-Range": rng})
		if err != nil {
			g.cancel(session)
			return off, err
		}
		status := resp.StatusCode
		if !last && status != http.StatusPermanentRedirect { // 308 Resume Incomplete
			err := readGError(resp)
			resp.Body.Close()
			g.cancel(session)
			return off, err
		}
		if last && status/100 != 2 {
			err := readGError(resp)
			resp.Body.Close()
			g.cancel(session)
			return off, err
		}
		resp.Body.Close()
		off += int64(n)
		if last {
			return off, nil
		}
	}
}

// cancel ends an unfinished upload session (Drive drops it, no file is made).
func (g *gdriveDriver) cancel(session string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if resp, err := g.request(ctx, http.MethodDelete, session, nil, nil); err == nil {
		resp.Body.Close()
	}
}

func (g *gdriveDriver) find(ctx context.Context, prefix string) ([]driveFile, error) {
	folder, err := g.folderIDFor(ctx)
	if err != nil {
		return nil, err
	}
	q := fmt.Sprintf("'%s' in parents and trashed = false", folder)
	var out []driveFile
	page := ""
	for {
		v := url.Values{"q": {q}, "fields": {"nextPageToken,files(id,name,size)"}, "pageSize": {"1000"}, "spaces": {"drive"}}
		if page != "" {
			v.Set("pageToken", page)
		}
		var res struct {
			Files []driveFile `json:"files"`
			Next  string      `json:"nextPageToken"`
		}
		if err := g.jsonCall(ctx, http.MethodGet, g.api+"/drive/v3/files?"+v.Encode(), nil, &res); err != nil {
			return nil, err
		}
		for _, f := range res.Files {
			if strings.HasPrefix(f.Name, prefix) {
				out = append(out, f)
			}
		}
		if res.Next == "" {
			return out, nil
		}
		page = res.Next
	}
}

type driveFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size string `json:"size"`
}

func (g *gdriveDriver) List(ctx context.Context, prefix string) ([]Object, error) {
	fs, err := g.find(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(fs))
	for _, f := range fs {
		n, _ := strconv.ParseInt(f.Size, 10, 64)
		out = append(out, Object{Name: f.Name, Size: n})
	}
	return out, nil
}

// Delete moves the snapshot to the Drive trash (recoverable for 30 days).
func (g *gdriveDriver) Delete(ctx context.Context, name string) error {
	fs, err := g.find(ctx, name)
	if err != nil {
		return err
	}
	for _, f := range fs {
		if f.Name != name {
			continue
		}
		if err := g.jsonCall(ctx, http.MethodPatch, g.api+"/drive/v3/files/"+url.PathEscape(f.ID), map[string]any{"trashed": true}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ---- OAuth device flow (hearthctl auth gdrive) ----

// DeviceCode is the first step of the device flow.
type DeviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// StartDeviceFlow asks Google for a code the user enters on another device.
func StartDeviceFlow(ctx context.Context, hc *http.Client, clientID string) (DeviceCode, error) {
	var dc DeviceCode
	form := url.Values{"client_id": {clientID}, "scope": {DriveScope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthBase()+"/device/code", strings.NewReader(form.Encode()))
	if err != nil {
		return dc, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return dc, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return dc, readGError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&dc)
	if dc.Interval <= 0 {
		dc.Interval = 5
	}
	return dc, err
}

// FinishDeviceFlow polls until the user approved, then returns the
// credentials to store.
func FinishDeviceFlow(ctx context.Context, hc *http.Client, clientID, clientSecret string, dc DeviceCode) (GDriveCredentials, error) {
	wait := time.Duration(dc.Interval) * time.Second
	for {
		select {
		case <-ctx.Done():
			return GDriveCredentials{}, ctx.Err()
		case <-time.After(wait):
		}
		form := url.Values{
			"client_id": {clientID}, "client_secret": {clientSecret}, "device_code": {dc.DeviceCode},
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthBase()+"/token", strings.NewReader(form.Encode()))
		if err != nil {
			return GDriveCredentials{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := hc.Do(req)
		if err != nil {
			return GDriveCredentials{}, err
		}
		var t struct {
			RefreshToken string `json:"refresh_token"`
			Error        string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&t)
		resp.Body.Close()
		switch {
		case t.RefreshToken != "":
			return GDriveCredentials{ClientID: clientID, ClientSecret: clientSecret, RefreshToken: t.RefreshToken}, nil
		case t.Error == "authorization_pending":
		case t.Error == "slow_down":
			wait += 5 * time.Second
		default:
			return GDriveCredentials{}, fmt.Errorf("google authorization failed: %s", cmpOr(t.Error, "HTTP "+strconv.Itoa(resp.StatusCode)))
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
