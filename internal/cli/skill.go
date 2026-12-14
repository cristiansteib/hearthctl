package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/agentskill"
	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// SkillInstallOutput is the JSON shape of `skill install`.
type SkillInstallOutput struct {
	Path    string `json:"path"`
	Changed bool   `json:"changed"`
	Version string `json:"version"`
	User    string `json:"user,omitempty"`
}

// SkillPathOutput is the JSON shape of `skill path`.
type SkillPathOutput struct {
	Path string `json:"path"`
}

// SkillPrintOutput is the JSON shape of `skill print --json`.
type SkillPrintOutput struct {
	Version string `json:"version"`
	Content string `json:"content"`
}

const skillFile = "SKILL.md"

// skillRelDir is where the skill lives below a home directory.
var skillRelDir = []string{".claude", "skills", "hearthctl"}

// Seams for tests.
var (
	skillLookupUser = user.Lookup
	skillRunAs      = func(ctx context.Context, argv []string) ([]byte, error) {
		return osexec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput()
	}
	skillHas = func(name string) bool { _, err := osexec.LookPath(name); return err == nil }
)

// asUserArgv runs bin with args as user, without a shell when possible:
// runuser, else su with a quoted command line. ok is false when neither
// exists.
func asUserArgv(has func(string) bool, user, bin string, args ...string) ([]string, bool) {
	if has("runuser") {
		return append([]string{"runuser", "-u", user, "--", bin}, args...), true
	}
	if has("su") {
		q := []string{shQuote(bin)}
		for _, a := range args {
			q = append(q, shQuote(a))
		}
		return []string{"su", "-s", "/bin/sh", user, "-c", strings.Join(q, " ")}, true
	}
	return nil, false
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// installSkill writes SKILL.md into dir, creating missing directories (0755)
// below base. base is trusted; every component below it must be a real
// directory (a symlink is refused). An identical file is left alone.
func installSkill(base string, rel []string, content []byte) (changed bool, err error) {
	d, err := safefs.OpenDir(base)
	if err != nil {
		return false, err
	}
	for _, c := range rel {
		sub, created, err := d.MkdirOpen(c, 0o755)
		d.Close()
		if err != nil {
			return false, err
		}
		if created {
			_ = sub.Chmod(0o755)
		}
		d = sub
	}
	defer d.Close()
	if have, err := d.ReadFile(skillFile, 1<<20); err == nil && bytes.Equal(have, content) {
		if info, err := d.Lstat(skillFile); err == nil && info.Mode.Perm() == 0o644 {
			return false, nil
		}
	}
	return true, d.WriteFile(skillFile, content, 0o644, nil)
}

// skillTarget returns (base, rel components) for --dir or the user's home.
func skillTarget(dir, home string) (string, []string, error) {
	if dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", nil, err
		}
		parts := strings.Split(strings.TrimPrefix(filepath.Clean(abs), "/"), "/")
		if len(parts) == 1 && parts[0] == "" {
			parts = nil
		}
		return "/", parts, nil
	}
	if home == "" {
		return "", nil, newErr(api.CodeInvalidArgument, "pass --dir", "cannot determine the home directory")
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	return home, skillRelDir, nil
}

func newSkillCmd(e *cliEnv) *cobra.Command {
	g := group("skill", "The hearthctl agent skill (SKILL.md for Claude Code and similar agents)")

	print := &cobra.Command{
		Use: "print", Short: "Print SKILL.md to stdout", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			c := agentskill.Render(e.version)
			if e.jsonOut {
				return writeJSON(e.out, SkillPrintOutput{Version: e.version, Content: string(c)})
			}
			_, err := e.out.Write(c)
			return err
		}),
	}

	var dir, userName string
	resolve := func() (base string, rel []string, u *user.User, err error) {
		home := os.Getenv("HOME")
		if userName != "" {
			if u, err = skillLookupUser(userName); err != nil {
				return "", nil, nil, newErr(api.CodeNotFound, "pass an existing local user", "user %q not found", userName)
			}
			home = u.HomeDir
		} else if home == "" {
			home, _ = os.UserHomeDir()
		}
		base, rel, err = skillTarget(dir, home)
		return base, rel, u, err
	}

	path := &cobra.Command{
		Use: "path", Short: "Print where `skill install` writes SKILL.md", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			base, rel, _, err := resolve()
			if err != nil {
				return err
			}
			out := SkillPathOutput{Path: filepath.Join(append(append([]string{base}, rel...), skillFile)...)}
			return e.p().emit(out, func(w io.Writer) { fmt.Fprintln(w, out.Path) })
		}),
	}

	install := &cobra.Command{
		Use:   "install",
		Short: "Install SKILL.md (default ~/.claude/skills/hearthctl/SKILL.md); idempotent",
		Long: `Write the agent skill for this hearthctl version. Directories are created 0755,
the file 0644, atomically; symlinked directories on the way are refused. With
--user as root, the install runs as that user (runuser/su): root never writes
into a user's home. Re-run after upgrading to refresh the version line.`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			base, rel, u, err := resolve()
			if err != nil {
				return err
			}
			target := filepath.Join(append(append([]string{base}, rel...), skillFile)...)
			if u != nil && strconv.Itoa(geteuid()) != u.Uid {
				if geteuid() != 0 {
					return newErr(api.CodePermissionDenied, "run it as "+u.Username+", or as root", "cannot install the skill for another user")
				}
				exe, _ := os.Executable()
				a := []string{"skill", "install", "--json", "--user", u.Username}
				if dir != "" {
					a = append(a, "--dir", dir)
				}
				argv, ok := asUserArgv(skillHas, u.Username, exe, a...)
				if !ok {
					return newErr(api.CodeUnavailable, "install runuser (util-linux) or su", "cannot switch to user %s", u.Username)
				}
				b, err := skillRunAs(cmd.Context(), argv)
				if err != nil {
					return newErr(api.CodeInternal, "", "skill install as %s: %v: %s", u.Username, err, strings.TrimSpace(string(b)))
				}
				out := SkillInstallOutput{Path: target, Version: e.version, User: u.Username}
				out.Changed = strings.Contains(string(b), `"changed": true`)
				return e.emitSkill(out)
			}
			changed, err := installSkill(base, rel, agentskill.Render(e.version))
			if err != nil {
				if errors.Is(err, safefs.ErrUnsafe) {
					return newErr(api.CodePermissionDenied,
						"a directory on the way is a symlink; pass the real path with --dir, e.g. --dir \"$(realpath ~/.claude)/skills/hearthctl\"",
						"refusing to write the skill through a symlink: %v", err)
				}
				if errors.Is(err, fs.ErrPermission) {
					return newErr(api.CodePermissionDenied, "run it as the owner of the directory", "%v", err)
				}
				return err
			}
			out := SkillInstallOutput{Path: target, Changed: changed, Version: e.version}
			if u != nil {
				out.User = u.Username
			}
			return e.emitSkill(out)
		}),
	}
	for _, c := range []*cobra.Command{path, install} {
		c.Flags().StringVar(&dir, "dir", "", "directory to hold SKILL.md (default ~/.claude/skills/hearthctl)")
		c.Flags().StringVar(&userName, "user", "", "install for this user (their home directory)")
	}

	g.AddCommand(
		annotate(print, "no", false, "SkillPrintOutput"),
		annotate(path, "no", false, "SkillPathOutput"),
		annotate(install, "no", true, "SkillInstallOutput"),
	)
	return g
}

func (e *cliEnv) emitSkill(out SkillInstallOutput) error {
	return e.p().emit(out, func(w io.Writer) {
		if out.Changed {
			fmt.Fprintf(w, "installed %s (hearthctl %s)\n", out.Path, out.Version)
		} else {
			fmt.Fprintf(w, "%s is up to date\n", out.Path)
		}
	})
}
