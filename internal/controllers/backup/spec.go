// Package backup makes scheduled, encrypted backups of local paths and keeps
// them in a destination of your choice (a local directory or mount, any
// S3-compatible storage, Google Drive), with retention.
//
// Each run streams the paths as a tar.gz through age encryption straight to
// the destination: nothing is staged on disk and memory stays small (one
// upload chunk). Only the age recipients (public keys) are on the host, so a
// copy of the backups, or the host itself, cannot decrypt them: restore needs
// the identity you keep elsewhere:
//
//	age -d -i key.txt etc-20261215T033000Z.tar.gz.age | tar -xz -C /restore
//
// Retention never touches objects other than this backup's own snapshots
// (named <backup>-<UTC time>.tar.gz.age) and only runs after a successful
// upload. It runs on demand: its process exists only during a backup.
package backup

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"filippo.io/age"
)

const (
	Name        = "backup"
	Description = "Encrypted, scheduled backups to a local disk, S3-compatible storage or Google Drive, with retention"

	DefaultInterval = 24 * time.Hour
	MinInterval     = 15 * time.Minute
	// DefaultGDriveSecret is the secret `hearthctl auth gdrive` stores.
	DefaultGDriveSecret = "gdrive"
	// DefaultGDriveFolder is the Drive folder backups go to.
	DefaultGDriveFolder = "hearthctl-backups"
)

// Spec is the backup controller's desired state.
type Spec struct {
	Backups []Backup `yaml:"backups" json:"backups"`
}

// Backup is one backup set (the Backup kind).
type Backup struct {
	Name       string `yaml:"name" json:"name"`
	BackupSpec `yaml:",inline" json:",inline"`
}

// BackupSpec is a Backup object's spec.
type BackupSpec struct {
	// Paths to back up (files or directories, absolute).
	Paths []string `yaml:"paths" json:"paths"`
	// Exclude: shell patterns matched against each path and its base name
	// (*.tmp, /var/lib/app/cache).
	Exclude     []string    `yaml:"exclude,omitempty" json:"exclude,omitempty"`
	Schedule    Schedule    `yaml:"schedule,omitempty" json:"schedule,omitempty"`
	Destination Destination `yaml:"destination" json:"destination"`
	Encryption  Encryption  `yaml:"encryption" json:"encryption"`
	Retention   Retention   `yaml:"retention,omitempty" json:"retention,omitempty"`
}

// Schedule: every Interval, or once a day at At (local time) when set.
type Schedule struct {
	Interval time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	At       string        `yaml:"at,omitempty" json:"at,omitempty"` // "03:30"
}

// Destination: exactly one is set.
type Destination struct {
	Local  *LocalDest  `yaml:"local,omitempty" json:"local,omitempty"`
	S3     *S3Dest     `yaml:"s3,omitempty" json:"s3,omitempty"`
	GDrive *GDriveDest `yaml:"gdrive,omitempty" json:"gdrive,omitempty"`
}

// LocalDest is a directory: a USB disk, a NAS mount. The daemon's sandbox
// must allow writing there (a ReadWritePaths= drop-in, see docs).
type LocalDest struct {
	Path string `yaml:"path" json:"path"`
}

// S3Dest is any S3-compatible storage: AWS S3, Cloudflare R2, Backblaze B2,
// MinIO, Wasabi...
type S3Dest struct {
	// Endpoint, e.g. https://<account>.r2.cloudflarestorage.com. Empty: AWS.
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Region   string `yaml:"region,omitempty" json:"region,omitempty"` // default us-east-1 (R2: auto)
	Bucket   string `yaml:"bucket" json:"bucket"`
	Prefix   string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	// AccessKeyID is not secret; the secret access key is a stored secret.
	AccessKeyID              string `yaml:"accessKeyID" json:"accessKeyID"`
	SecretAccessKeySecretRef string `yaml:"secretAccessKeySecretRef" json:"secretAccessKeySecretRef"`
}

// GDriveDest is a folder in Google Drive. `hearthctl auth gdrive` stores
// the OAuth credentials (scope drive.file: hearthctl sees only the files it
// created).
type GDriveDest struct {
	Folder               string `yaml:"folder,omitempty" json:"folder,omitempty"`
	CredentialsSecretRef string `yaml:"credentialsSecretRef,omitempty" json:"credentialsSecretRef,omitempty"`
}

// Encryption: age recipients (public keys, age1...). Make one with
// `age-keygen -o key.txt` on another machine and keep key.txt safe: it is
// the only way to read the backups.
type Encryption struct {
	Recipients []string `yaml:"recipients" json:"recipients"`
}

// Retention keeps, like restic's forget: the newest KeepLast snapshots, plus
// the newest one of each of the last KeepDaily days, KeepWeekly weeks and
// KeepMonthly months. The newest snapshot is always kept. All zero: keep
// everything.
type Retention struct {
	KeepLast    int `yaml:"keepLast,omitempty" json:"keepLast,omitempty"`
	KeepDaily   int `yaml:"keepDaily,omitempty" json:"keepDaily,omitempty"`
	KeepWeekly  int `yaml:"keepWeekly,omitempty" json:"keepWeekly,omitempty"`
	KeepMonthly int `yaml:"keepMonthly,omitempty" json:"keepMonthly,omitempty"`
}

// DefaultRetention keeps a week of dailies, a month of weeklies and half a
// year of monthlies.
func DefaultRetention() Retention { return Retention{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 6} }

// DefaultSpec returns the spec used when fields are omitted.
func DefaultSpec() Spec { return Spec{Backups: []Backup{}} }

func (b BackupSpec) withDefaults() BackupSpec {
	if b.Schedule.Interval == 0 {
		b.Schedule.Interval = DefaultInterval
	}
	if b.Retention == (Retention{}) {
		b.Retention = DefaultRetention()
	}
	if g := b.Destination.GDrive; g != nil {
		c := *g
		if c.Folder == "" {
			c.Folder = DefaultGDriveFolder
		}
		if c.CredentialsSecretRef == "" {
			c.CredentialsSecretRef = DefaultGDriveSecret
		}
		b.Destination.GDrive = &c
	}
	if s := b.Destination.S3; s != nil && s.Region == "" {
		c := *s
		c.Region = "us-east-1"
		b.Destination.S3 = &c
	}
	return b
}

var (
	secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	bucketRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	atRe         = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	prefixRe     = regexp.MustCompile(`^[A-Za-z0-9._/-]*$`)
)

// Validate checks one backup's spec without I/O.
func (b BackupSpec) Validate() error {
	var errs []error
	if len(b.Paths) == 0 {
		errs = append(errs, errors.New("paths: list at least one path"))
	}
	for _, p := range b.Paths {
		if !filepath.IsAbs(p) {
			errs = append(errs, fmt.Errorf("paths: %q is not absolute", p))
		}
	}
	for _, p := range b.Exclude {
		if _, err := path.Match(p, ""); err != nil || p == "" {
			errs = append(errs, fmt.Errorf("exclude: bad pattern %q", p))
		}
	}
	if iv := b.Schedule.Interval; iv != 0 && iv < MinInterval {
		errs = append(errs, fmt.Errorf("schedule.interval %s is below the minimum %s", iv, MinInterval))
	}
	if b.Schedule.At != "" && !atRe.MatchString(b.Schedule.At) {
		errs = append(errs, fmt.Errorf("schedule.at %q: want HH:MM (24h, local time)", b.Schedule.At))
	}
	d := b.Destination
	n := 0
	if d.Local != nil {
		n++
		if !filepath.IsAbs(d.Local.Path) {
			errs = append(errs, fmt.Errorf("destination.local.path %q is not absolute", d.Local.Path))
		}
		for _, p := range b.Paths {
			if rel, err := filepath.Rel(p, d.Local.Path); err == nil && !strings.HasPrefix(rel, "..") {
				errs = append(errs, fmt.Errorf("destination.local.path is inside the backed-up path %s", p))
			}
		}
	}
	if s := d.S3; s != nil {
		n++
		if !bucketRe.MatchString(s.Bucket) {
			errs = append(errs, fmt.Errorf("destination.s3.bucket %q is not a bucket name", s.Bucket))
		}
		if s.Endpoint != "" {
			if u, err := url.Parse(s.Endpoint); err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
				errs = append(errs, fmt.Errorf("destination.s3.endpoint %q: want https://host", s.Endpoint))
			}
		}
		if s.AccessKeyID == "" {
			errs = append(errs, errors.New("destination.s3.accessKeyID is required"))
		}
		if !secretNameRe.MatchString(s.SecretAccessKeySecretRef) {
			errs = append(errs, fmt.Errorf("destination.s3.secretAccessKeySecretRef %q: not a secret name", s.SecretAccessKeySecretRef))
		}
		if !prefixRe.MatchString(s.Prefix) || strings.Contains(s.Prefix, "..") {
			errs = append(errs, fmt.Errorf("destination.s3.prefix %q: letters, digits, . _ - and /", s.Prefix))
		}
	}
	if g := d.GDrive; g != nil {
		n++
		if g.CredentialsSecretRef != "" && !secretNameRe.MatchString(g.CredentialsSecretRef) {
			errs = append(errs, fmt.Errorf("destination.gdrive.credentialsSecretRef %q: not a secret name", g.CredentialsSecretRef))
		}
		if strings.ContainsAny(g.Folder, "'\\/") {
			errs = append(errs, fmt.Errorf("destination.gdrive.folder %q: no quotes or slashes", g.Folder))
		}
	}
	if n != 1 {
		errs = append(errs, errors.New("destination: set exactly one of local, s3 and gdrive"))
	}
	if len(b.Encryption.Recipients) == 0 {
		errs = append(errs, errors.New("encryption.recipients: add at least one age public key (age-keygen -y key.txt); backups are always encrypted"))
	} else if _, err := parseRecipients(b.Encryption.Recipients); err != nil {
		errs = append(errs, fmt.Errorf("encryption.recipients: %w", err))
	}
	r := b.Retention
	if r.KeepLast < 0 || r.KeepDaily < 0 || r.KeepWeekly < 0 || r.KeepMonthly < 0 {
		errs = append(errs, errors.New("retention: counts must not be negative"))
	}
	return errors.Join(errs...)
}

func parseRecipients(rs []string) ([]age.Recipient, error) {
	out, err := age.ParseRecipients(strings.NewReader(strings.Join(rs, "\n")))
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Validate checks the whole spec.
func (s Spec) Validate() error {
	var errs []error
	seen := map[string]bool{}
	for i, b := range s.Backups {
		if b.Name == "" {
			errs = append(errs, fmt.Errorf("backups[%d]: name is required", i))
		}
		if seen[b.Name] {
			errs = append(errs, fmt.Errorf("backups: duplicate name %q", b.Name))
		}
		seen[b.Name] = true
		if err := b.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("backup %s: %w", b.Name, err))
		}
	}
	return errors.Join(errs...)
}

// secretRefs returns the secrets the spec refers to.
func (s Spec) secretRefs() []string {
	var out []string
	for _, b := range s.Backups {
		b.BackupSpec = b.withDefaults()
		if s3 := b.Destination.S3; s3 != nil {
			out = append(out, s3.SecretAccessKeySecretRef)
		}
		if g := b.Destination.GDrive; g != nil {
			out = append(out, g.CredentialsSecretRef)
		}
	}
	return out
}

// next returns when a backup last run at last is due again.
func (s Schedule) next(last time.Time) time.Time {
	if last.IsZero() {
		return time.Time{} // never ran: due now
	}
	if s.At == "" {
		return last.Add(s.Interval)
	}
	h, m := 0, 0
	fmt.Sscanf(s.At, "%d:%d", &h, &m)
	l := last.Local()
	t := time.Date(l.Year(), l.Month(), l.Day(), h, m, 0, 0, time.Local)
	for !t.After(last) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}
