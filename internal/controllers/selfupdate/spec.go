// Package selfupdate checks for new hearthctl releases and, when auto is on,
// asks the root update helper (hearthctl-update.path) to install them by
// writing <state>/update/request.jsonc. It never downloads or installs
// anything itself: the daemon stays unprivileged.
package selfupdate

import (
	"errors"
	"fmt"
	"time"

	"github.com/cristiansteib/hearthctl/internal/update"
)

const (
	Name        = "selfupdate"
	Description = "Check for new signed hearthctl releases and request automatic updates"

	DefaultInterval = 24 * time.Hour
	MinInterval     = time.Hour
)

// Spec is the selfupdate controller's desired state.
type Spec struct {
	Interval   time.Duration `yaml:"interval,omitempty" json:"interval,omitempty"`
	Auto       bool          `yaml:"auto" json:"auto"`
	Prerelease bool          `yaml:"prerelease" json:"prerelease"`
	Repo       string        `yaml:"repo,omitempty" json:"repo,omitempty"`
}

// DefaultSpec returns the spec used when fields are omitted.
func DefaultSpec() Spec {
	return Spec{Interval: DefaultInterval, Auto: true, Repo: update.DefaultRepo}
}

// Validate checks the spec without doing I/O.
func (s Spec) Validate() error {
	var errs []error
	if s.Interval < MinInterval {
		errs = append(errs, fmt.Errorf("interval %s is below the minimum %s", s.Interval, MinInterval))
	}
	if !update.ValidRepo(s.Repo) {
		errs = append(errs, fmt.Errorf("repo %q must be owner/name", s.Repo))
	}
	return errors.Join(errs...)
}
