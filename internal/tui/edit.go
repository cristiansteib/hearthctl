package tui

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/resources"
)

// editSession is one edit (or add) round trip through $EDITOR. Like kubectl
// edit, a failed apply reopens the file with the error as comments on top.
type editSession struct {
	kind       resources.Kind
	name       string // "" when adding
	path       string
	original   string
	lastFailed string
}

type (
	editReadyMsg struct {
		s   *editSession
		err error
	}
	editorDoneMsg struct {
		s   *editSession
		err error
	}
	editAppliedMsg struct {
		s       *editSession
		content string
		results []resources.ApplyResult
		err     error
		// fresh is the stored object, re-read after a conflict.
		fresh     string
		freshName string
	}
)

const (
	errPrefix   = "# error: "
	mineHeader  = "# your change (not applied):"
	mineTrailer = "# ---- end of your change ----"
)

// newEditSession writes content to a private (0600) temp file.
func newEditSession(k resources.Kind, name, content string) tea.Msg {
	f, err := os.CreateTemp("", "hearthctl-edit-*.yaml")
	if err != nil {
		return editReadyMsg{err: err}
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		os.Remove(f.Name())
		return editReadyMsg{err: err}
	}
	if _, err := f.WriteString(content); err != nil {
		os.Remove(f.Name())
		return editReadyMsg{err: err}
	}
	return editReadyMsg{s: &editSession{kind: k, name: name, path: f.Name(), original: content}}
}

func (m *Model) openEditor(s *editSession) tea.Cmd {
	return m.runEditor(s.path, func(err error) tea.Msg { return editorDoneMsg{s: s, err: err} })
}

// stripErrors removes the error and conflict headers added by the reopen loop.
func stripErrors(s string) string {
	if strings.HasPrefix(s, mineHeader) {
		if i := strings.Index(s, mineTrailer+"\n"); i >= 0 {
			s = s[i+len(mineTrailer)+1:]
		}
	}
	for strings.HasPrefix(s, errPrefix) {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			return ""
		}
		s = s[i+1:]
	}
	return s
}

func (m *Model) onEditorDone(msg editorDoneMsg) tea.Cmd {
	s := msg.s
	if msg.err != nil {
		os.Remove(s.path)
		return m.setFlash(fmt.Sprintf("Couldn't run the editor: %v. Set $EDITOR (or $VISUAL) to an editor that is installed", msg.err), "bad")
	}
	b, err := os.ReadFile(s.path)
	if err != nil {
		os.Remove(s.path)
		return m.flashErr(err)
	}
	content := stripErrors(string(b))
	switch {
	case strings.TrimSpace(content) == "" || content == s.original:
		os.Remove(s.path)
		return m.setFlash("Edit cancelled, no changes made", "")
	case content == s.lastFailed:
		os.Remove(s.path)
		return m.setFlash("Edit cancelled, no valid changes were saved", "warn")
	}
	st := m.o.Store
	ctx, cancel := m.opCtx(30 * time.Second)
	return tea.Batch(m.startBusy(), func() tea.Msg {
		defer cancel()
		objs, err := decodeObjects(content, s)
		if err != nil {
			return editAppliedMsg{s: s, content: content, err: err}
		}
		res, err := st.Apply(ctx, objs, false)
		msg := editAppliedMsg{s: s, content: content, results: res, err: err}
		if errors.Is(err, resources.ErrConflict) && len(objs) == 1 {
			o, gerr := st.Get(ctx, objs[0].Kind, objs[0].Metadata.Name)
			if gerr == nil {
				o.Status = nil
				if b, merr := marshalObject(o); merr == nil {
					msg.fresh, msg.freshName = string(b), o.Metadata.Name
				}
			}
		}
		return msg
	})
}

func decodeObjects(content string, s *editSession) ([]resources.Object, error) {
	objs, err := resources.DecodeObjects(strings.NewReader(content))
	if err != nil {
		return nil, err
	}
	for i := range objs {
		o := &objs[i]
		if o.Kind == "" {
			o.Kind = s.kind.Name
		}
		if o.APIVersion == "" {
			o.APIVersion = resources.APIVersion
		}
		if o.Metadata.Name == "" {
			return nil, fmt.Errorf("%w: metadata.name is required", resources.ErrInvalid)
		}
	}
	if len(objs) == 0 {
		return nil, fmt.Errorf("%w: no object in the file", resources.ErrInvalid)
	}
	if s.name != "" && (len(objs) != 1 || objs[0].Metadata.Name != s.name) {
		return nil, errNameChange
	}
	return objs, nil
}

func (m *Model) onEditApplied(msg editAppliedMsg) tea.Cmd {
	m.endBusy()
	s := msg.s
	if msg.fresh != "" {
		var b strings.Builder
		b.WriteString(mineHeader + "\n")
		for _, l := range strings.Split(strings.TrimRight(msg.content, "\n"), "\n") {
			b.WriteString("# " + l + "\n")
		}
		b.WriteString(mineTrailer + "\n")
		s.name, s.original, s.lastFailed = msg.freshName, msg.fresh, ""
		if err := os.WriteFile(s.path, []byte(b.String()+msg.fresh), 0o600); err != nil {
			os.Remove(s.path)
			return m.flashErr(err)
		}
		return tea.Batch(m.setFlash("Changed by someone else since you opened it. Reopened with the latest version", "warn"), m.openEditor(s))
	}
	if msg.err != nil {
		s.lastFailed = msg.content
		var hdr strings.Builder
		for _, l := range strings.Split(errText(msg.err), "\n") {
			hdr.WriteString(errPrefix + l + "\n")
		}
		hdr.WriteString(errPrefix + "Fix the problem and save, or quit without saving to cancel.\n")
		if err := os.WriteFile(s.path, []byte(hdr.String()+msg.content), 0o600); err != nil {
			os.Remove(s.path)
			return m.flashErr(err)
		}
		return tea.Batch(m.flashErr(msg.err), m.openEditor(s))
	}
	os.Remove(s.path)
	var parts []string
	for _, r := range msg.results {
		parts = append(parts, resultText(r))
	}
	if len(parts) == 0 {
		parts = []string{"Applied"}
	}
	if s.name == "" && len(msg.results) > 0 {
		m.selName = msg.results[0].Name
	}
	return tea.Batch(m.setFlash(strings.Join(parts, "; "), ""), m.refresh())
}
