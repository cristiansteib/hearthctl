package resources

import (
	"encoding/json"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// Status types. Object.Status holds one of these pointers (or nil when the
// daemon is not reachable): *ControllerStatus, *DNSRecordStatus,
// *EventStatus, *SecretStatus. They carry yaml and json tags so `get -o
// yaml` and `--json` render the same field names.

// Condition mirrors runtime.Condition.
type Condition struct {
	Type               string    `yaml:"type" json:"type"`
	Status             string    `yaml:"status" json:"status"`
	Reason             string    `yaml:"reason,omitempty" json:"reason,omitempty"`
	Message            string    `yaml:"message,omitempty" json:"message,omitempty"`
	LastTransitionTime time.Time `yaml:"lastTransitionTime" json:"lastTransitionTime"`
}

// ControllerStatus is the status of a Controller object.
type ControllerStatus struct {
	Phase               string      `yaml:"phase" json:"phase"`
	Conditions          []Condition `yaml:"conditions,omitempty" json:"conditions,omitempty"`
	LastReconcileTime   *time.Time  `yaml:"lastReconcileTime,omitempty" json:"lastReconcileTime,omitempty"`
	LastSuccessTime     *time.Time  `yaml:"lastSuccessTime,omitempty" json:"lastSuccessTime,omitempty"`
	NextReconcileTime   *time.Time  `yaml:"nextReconcileTime,omitempty" json:"nextReconcileTime,omitempty"`
	ConsecutiveFailures int         `yaml:"consecutiveFailures" json:"consecutiveFailures"`
	LastError           string      `yaml:"lastError,omitempty" json:"lastError,omitempty"`
	// Details is the controller's own observed state, decoded from JSON.
	Details any `yaml:"details,omitempty" json:"details,omitempty"`
}

// NewControllerStatus converts a runtime status.
func NewControllerStatus(s runtime.ControllerStatus) *ControllerStatus {
	out := &ControllerStatus{
		Phase: string(s.Phase), LastReconcileTime: s.LastReconcileTime, LastSuccessTime: s.LastSuccessTime,
		NextReconcileTime: s.NextReconcileTime, ConsecutiveFailures: s.ConsecutiveFailures, LastError: s.LastError,
	}
	for _, c := range s.Conditions {
		out.Conditions = append(out.Conditions, Condition{
			Type: c.Type, Status: string(c.Status), Reason: c.Reason, Message: c.Message, LastTransitionTime: c.LastTransitionTime,
		})
	}
	if len(s.Details) > 0 {
		var d any
		if json.Unmarshal(s.Details, &d) == nil {
			out.Details = d
		}
	}
	return out
}

// Condition returns the condition of type t, if present.
func (s *ControllerStatus) Condition(t string) (Condition, bool) {
	if s == nil {
		return Condition{}, false
	}
	for _, c := range s.Conditions {
		if c.Type == t {
			return c, true
		}
	}
	return Condition{}, false
}

// DNSRecordObserved is one record type's observed state in Cloudflare.
type DNSRecordObserved struct {
	Type        string     `yaml:"type" json:"type"`
	RecordID    string     `yaml:"recordId,omitempty" json:"recordId,omitempty"`
	Current     string     `yaml:"current,omitempty" json:"current,omitempty"`
	Desired     string     `yaml:"desired,omitempty" json:"desired,omitempty"`
	InSync      bool       `yaml:"inSync" json:"inSync"`
	Reason      string     `yaml:"reason,omitempty" json:"reason,omitempty"`
	LastError   string     `yaml:"lastError,omitempty" json:"lastError,omitempty"`
	LastChanged *time.Time `yaml:"lastChanged,omitempty" json:"lastChanged,omitempty"`
}

// DNSRecordStatus is the status of a DNSRecord object. With one record type
// the top-level fields are that type's; when an untyped record expands to A
// and AAAA, InSync is true only when both are, Current/Desired join the
// values with ", " and Observed lists each type.
type DNSRecordStatus struct {
	InSync      bool                `yaml:"inSync" json:"inSync"`
	Current     string              `yaml:"current,omitempty" json:"current,omitempty"`
	Desired     string              `yaml:"desired,omitempty" json:"desired,omitempty"`
	Reason      string              `yaml:"reason,omitempty" json:"reason,omitempty"`
	RecordID    string              `yaml:"recordId,omitempty" json:"recordId,omitempty"`
	LastError   string              `yaml:"lastError,omitempty" json:"lastError,omitempty"`
	LastChanged *time.Time          `yaml:"lastChanged,omitempty" json:"lastChanged,omitempty"`
	Observed    []DNSRecordObserved `yaml:"observed,omitempty" json:"observed,omitempty"`
}

// EventStatus is the content of an Event object.
type EventStatus struct {
	Kind       string `yaml:"kind" json:"kind"` // Normal | Warning
	Controller string `yaml:"controller" json:"controller"`
	Reason     string `yaml:"reason" json:"reason"`
	Message    string `yaml:"message" json:"message"`
}

// SecretStatus is the metadata of a Secret object. Values are never exposed.
type SecretStatus struct {
	Provider string     `yaml:"provider,omitempty" json:"provider,omitempty"`
	Present  bool       `yaml:"present" json:"present"`
	Source   string     `yaml:"source,omitempty" json:"source,omitempty"` // file (an encrypted <name>.enc)
	Modified *time.Time `yaml:"modified,omitempty" json:"modified,omitempty"`
	// SetWith is the command that stores or rotates the value.
	SetWith string `yaml:"setWith,omitempty" json:"setWith,omitempty"`
}
