package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// s3PartSize is the upload chunk: the S3 minimum for multipart parts, and
// the most memory a backup holds at once.
const s3PartSize = 5 << 20

// s3Driver speaks the S3 API (SigV4) with net/http: PutObject for small
// archives, multipart upload otherwise (aborted on any error, so a failed
// backup leaves nothing behind).
type s3Driver struct {
	endpoint  string // scheme://host
	region    string
	bucket    string
	prefix    string // "" or ends with "/"
	keyID     string
	secret    string
	pathStyle bool
	http      *http.Client
	now       func() time.Time
	partSize  int
}

func newS3Driver(d S3Dest, backup, secret string, hc *http.Client) *s3Driver {
	s := &s3Driver{
		region: d.Region, bucket: d.Bucket, keyID: d.AccessKeyID, secret: secret,
		http: hc, now: time.Now, partSize: s3PartSize,
	}
	if d.Endpoint == "" {
		s.endpoint = "https://s3." + d.Region + ".amazonaws.com"
	} else {
		s.endpoint, s.pathStyle = strings.TrimSuffix(d.Endpoint, "/"), true
	}
	p := strings.Trim(d.Prefix, "/")
	if p != "" {
		p += "/"
	}
	s.prefix = p + backup + "/"
	return s
}

func (s *s3Driver) Describe() string { return "s3://" + s.bucket + "/" + s.prefix }

// url returns the request URL for key ("" = the bucket).
func (s *s3Driver) url(key string, q url.Values) *url.URL {
	u, _ := url.Parse(s.endpoint)
	if s.pathStyle {
		u.Path = "/" + s.bucket + "/" + key
	} else {
		u.Host = s.bucket + "." + u.Host
		u.Path = "/" + key
	}
	if q != nil {
		u.RawQuery = q.Encode()
	}
	return u
}

// s3Error is an S3 error response.
type s3Error struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (e *s3Error) Error() string {
	if e.Code == "" {
		return "s3: HTTP " + strconv.Itoa(e.Status)
	}
	return fmt.Sprintf("s3: %s: %s (HTTP %d)", e.Code, e.Message, e.Status)
}

func (s *s3Driver) do(ctx context.Context, method string, u *url.URL, body []byte, out any) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	s.sign(req, body)
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		e := &s3Error{Status: resp.StatusCode}
		_ = xml.Unmarshal(data, e)
		return nil, e
	}
	if out != nil {
		if err := xml.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("s3: decode %s response: %w", method, err)
		}
	}
	return resp, nil
}

func (s *s3Driver) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	key := s.prefix + name
	buf := make([]byte, s.partSize)
	n, err := readChunk(r, buf)
	if err == io.EOF {
		_, perr := s.do(ctx, http.MethodPut, s.url(key, nil), buf[:n], nil)
		return int64(n), perr
	}
	if err != nil {
		return 0, err
	}
	var up struct {
		UploadID string `xml:"UploadId"`
	}
	if _, err := s.do(ctx, http.MethodPost, s.url(key, url.Values{"uploads": {""}}), nil, &up); err != nil {
		return 0, err
	}
	if up.UploadID == "" {
		return 0, errors.New("s3: no upload id")
	}
	abort := func() {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = s.do(actx, http.MethodDelete, s.url(key, url.Values{"uploadId": {up.UploadID}}), nil, nil)
	}
	type part struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	var parts []part
	var total int64
	for num := 1; ; num++ {
		if num > 10000 {
			abort()
			return total, errors.New("s3: archive too large (over 10000 parts)")
		}
		resp, err := s.do(ctx, http.MethodPut, s.url(key, url.Values{
			"partNumber": {strconv.Itoa(num)}, "uploadId": {up.UploadID},
		}), buf[:n], nil)
		if err != nil {
			abort()
			return total, err
		}
		parts = append(parts, part{Number: num, ETag: resp.Header.Get("ETag")})
		total += int64(n)
		if err == nil && n < len(buf) {
			break
		}
		n, err = readChunk(r, buf)
		if err != nil && err != io.EOF {
			abort()
			return total, err
		}
		if n == 0 {
			break
		}
	}
	body, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{Parts: parts})
	if _, err := s.do(ctx, http.MethodPost, s.url(key, url.Values{"uploadId": {up.UploadID}}), body, nil); err != nil {
		abort()
		return total, err
	}
	return total, nil
}

func (s *s3Driver) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {s.prefix + prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		var res struct {
			Contents []struct {
				Key  string `xml:"Key"`
				Size int64  `xml:"Size"`
			} `xml:"Contents"`
			Truncated bool   `xml:"IsTruncated"`
			Next      string `xml:"NextContinuationToken"`
		}
		if _, err := s.do(ctx, http.MethodGet, s.url("", q), nil, &res); err != nil {
			return nil, err
		}
		for _, c := range res.Contents {
			name := strings.TrimPrefix(c.Key, s.prefix)
			if !strings.Contains(name, "/") {
				out = append(out, Object{Name: name, Size: c.Size})
			}
		}
		if !res.Truncated || res.Next == "" {
			return out, nil
		}
		token = res.Next
	}
}

func (s *s3Driver) Delete(ctx context.Context, name string) error {
	_, err := s.do(ctx, http.MethodDelete, s.url(s.prefix+name, nil), nil, nil)
	return err
}

// ---- AWS Signature Version 4 ----

func sha256hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

// awsEscape is S3's URI encoding: everything but A-Z a-z 0-9 - _ . ~ is
// percent-encoded; '/' too unless it separates path segments.
func awsEscape(s string, path bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && path:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// sign adds the SigV4 Authorization header (payload hash signed).
func (s *s3Driver) sign(req *http.Request, body []byte) {
	now := s.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	payload := sha256hex(body)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payload)

	q := req.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var cq []string
	for _, k := range keys {
		for _, v := range q[k] {
			cq = append(cq, awsEscape(k, false)+"="+awsEscape(v, false))
		}
	}
	// Rebuild the query exactly as signed.
	req.URL.RawQuery = strings.Join(cq, "&")

	headers := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payload,
		"x-amz-date":           amzDate,
	}
	names := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{
		req.Method, awsEscape(req.URL.Path, true), req.URL.RawQuery, ch.String(), signed, payload,
	}, "\n")
	scope := day + "/" + s.region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256hex([]byte(canonical))
	k := hmacSHA256([]byte("AWS4"+s.secret), day)
	k = hmacSHA256(k, s.region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.keyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}
