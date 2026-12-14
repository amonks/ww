package main

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	_ "modernc.org/sqlite"
	"monks.co/ww/ww"
)

// runMainEnv makes the test binary act as ww itself. Each CLI invocation in
// these tests is a fresh process in its own working directory, with flag
// state, cwd, and exit code exactly as a shell would give them.
const runMainEnv = "WW_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// isolate points HOME, and with it the whole pool, at a scratch directory, and
// gives jj a config of its own there. A test must never touch the operator's
// real pool: a mistaken call writes into its state.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	jjConfig := filepath.Join(home, "jj.toml")
	if err := os.WriteFile(jjConfig, []byte("user.name = \"t\"\nuser.email = \"t@example.com\"\n"), 0o644); err != nil {
		t.Fatalf("write jj config: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("JJ_CONFIG", jjConfig)
	return home
}

func initRepo(t *testing.T, home string) string {
	t.Helper()
	repo := filepath.Join(home, "app")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runIn(t, repo, "jj", "git", "init", "--quiet")
	return repo
}

func runIn(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var stderr []byte
		if exitErr, ok := err.(*exec.ExitError); ok {
			stderr = exitErr.Stderr
		}
		t.Fatalf("%s %s in %s: %v: %s", name, strings.Join(args, " "), dir, err, stderr)
	}
	return strings.TrimSpace(string(out))
}

// wwIn runs the ww CLI in dir and returns its trimmed stdout and stderr.
func wwIn(t *testing.T, dir string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

func mustWW(t *testing.T, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, err := wwIn(t, dir, args...)
	if err != nil {
		t.Fatalf("ww %s in %s: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), dir, err, stdout, stderr)
	}
	return stdout
}

func listWorkspaces(t *testing.T, dir string) map[string]ww.Status {
	t.Helper()
	var items []ww.Info
	if err := json.Unmarshal([]byte(mustWW(t, dir, "list", "--json", "--all")), &items); err != nil {
		t.Fatalf("decode ww list: %v", err)
	}
	statuses := map[string]ww.Status{}
	for _, item := range items {
		statuses[item.Name] = item.Status
	}
	return statuses
}

// repoSources reads the source paths of every repo the pool has registered,
// straight from its state.
func repoSources(t *testing.T, home string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(home, ".local", "state", "ww", "state.db"))
	if err != nil {
		t.Fatalf("open state db: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT source_path FROM repos ORDER BY source_path")
	if err != nil {
		t.Fatalf("query repos: %v", err)
	}
	defer rows.Close()
	var sources []string
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			t.Fatalf("scan repo: %v", err)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read repos: %v", err)
	}
	return sources
}

// Every command run from inside a pool workspace works on the pool of the repo
// that workspace came from — not on a pool keyed on the workspace itself.
func TestCLI_FromInsideAWorkspace(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)

	ws1 := mustWW(t, repo, "acquire", "--purpose", "first")
	sub := filepath.Join(ws1, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if got := listWorkspaces(t, sub); got["ws-001"] != ww.StatusAcquired || len(got) != 1 {
		t.Fatalf("list from inside ws-001: got %v, want ws-001 acquired", got)
	}

	ws2 := mustWW(t, sub, "acquire", "--purpose", "second")
	if filepath.Dir(ws2) != filepath.Dir(ws1) || filepath.Base(ws2) != "ws-002" {
		t.Fatalf("acquire from inside ws-001 gave %s, want ws-002 beside %s", ws2, ws1)
	}

	if out := mustWW(t, ws2, "release"); out != "released workspace ws-002" {
		t.Fatalf("release from inside ws-002 printed %q", out)
	}
	if out := mustWW(t, sub, "release"); out != "released workspace ws-001" {
		t.Fatalf("release from inside ws-001 printed %q", out)
	}
	if got := listWorkspaces(t, repo); got["ws-001"] != ww.StatusAvailable || got["ws-002"] != ww.StatusAvailable || len(got) != 2 {
		t.Fatalf("after releases: got %v, want ws-001 and ws-002 available", got)
	}

	if got := repoSources(t, home); len(got) != 1 || filepath.Base(got[0]) != "app" {
		t.Fatalf("registered repos: got %v, want only the source repo", got)
	}

	// destroy-all would delete the workspace it runs in, along with every
	// other session's, so from inside one it is refused — even when -C / --repo
	// points at the source repo. Recreate sub since releasing ws1 cleaned it.
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	for _, tc := range []struct {
		name string
		dir  string
		args []string
	}{
		{"plain", ws1, []string{"destroy-all"}},
		{"-C source from ws root", ws1, []string{"-C", repo, "destroy-all"}},
		{"-C source from ws subdir", sub, []string{"destroy-all", "--repo", repo}},
	} {
		if _, stderr, err := wwIn(t, tc.dir, tc.args...); err == nil || !strings.Contains(stderr, "inside pool workspace ws-001") {
			t.Fatalf("destroy-all (%s): err %v, stderr %q", tc.name, err, stderr)
		}
		if got := listWorkspaces(t, repo); len(got) != 2 {
			t.Fatalf("after refused destroy-all (%s): got %v, want both workspaces", tc.name, got)
		}
		for _, ws := range []string{ws1, ws2} {
			if _, err := os.Stat(ws); err != nil {
				t.Fatalf("after refused destroy-all (%s): workspace dir %s missing: %v", tc.name, ws, err)
			}
		}
	}
	mustWW(t, repo, "destroy-all")
	if got := listWorkspaces(t, repo); len(got) != 0 {
		t.Fatalf("after destroy-all from the source repo: got %v, want none", got)
	}
}

// A bare release outside any pool workspace has nothing to name, and says so.
func TestCLI_ReleaseOutsideAWorkspaceNeedsAName(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	mustWW(t, repo, "acquire", "--purpose", "held")

	_, stderr, err := wwIn(t, repo, "release")
	if err == nil {
		t.Fatal("bare release in the source repo succeeded")
	}
	if !strings.Contains(stderr, "not inside a pool workspace") {
		t.Fatalf("bare release in the source repo: stderr %q", stderr)
	}
	if got := listWorkspaces(t, repo); got["ws-001"] != ww.StatusAcquired {
		t.Fatalf("ws-001 should still be acquired, got %v", got)
	}
}

// --rev is a revset typed where the shell is, so inside a pool workspace @ is
// that workspace's working copy, as it is to jj there — not the source repo's.
func TestCLI_RevResolvesWhereItWasTyped(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	runIn(t, repo, "jj", "describe", "-m", "source work")

	ws1 := mustWW(t, repo, "acquire", "--purpose", "first", "--rev", "root()")
	runIn(t, ws1, "jj", "describe", "-m", "ws1 work")

	ws2 := mustWW(t, ws1, "acquire", "--purpose", "stacked")
	if got := runIn(t, ws2, "jj", "log", "--no-graph", "-r", "@-", "-T", "description"); got != "ws1 work" {
		t.Fatalf("acquire from ws-001 built on %q, want ws-001's change", got)
	}

	// exec runs its command in a pty, where jj would start a pager.
	out := mustWW(t, ws1, "exec", "--purpose", "probe", "--", "jj", "--no-pager", "log", "--no-graph", "-r", "@-", "-T", "description")
	if !strings.Contains(out, "ws1 work") {
		t.Fatalf("exec from ws-001 built on %q, want ws-001's change", out)
	}

	// One revision or none: a revset naming several is an error, not a merge.
	if _, stderr, err := wwIn(t, ws1, "acquire", "--purpose", "merge", "--rev", "@ | root()"); err == nil {
		t.Fatalf("acquire with a two-revision --rev from ws-001 succeeded; stderr %q", stderr)
	}

	ws3 := mustWW(t, repo, "acquire", "--purpose", "from source")
	if got := runIn(t, ws3, "jj", "log", "--no-graph", "-r", "@-", "-T", "description"); got != "source work" {
		t.Fatalf("acquire from the source repo built on %q, want the source repo's change", got)
	}
}

// The table answers how long each workspace has been in its status — held
// since its acquire, parked since its release — in one FOR column. A
// workspace's creation is not on it: a pooled workspace was created whenever
// the pool last grew, which says nothing about the one using it now.
func TestFormatWorkspaceTable(t *testing.T) {
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	created := now.Add(-10 * 24 * time.Hour)
	items := []ww.Info{
		{Name: "ws-001", Status: ww.StatusAcquired, Rev: "kmqpxlzwvnrt", Purpose: "fix", Path: "/ws/ws-001",
			CreatedAt: created, AcquiredAt: now.Add(-2 * time.Hour), UpdatedAt: now.Add(-2*time.Hour + time.Second)},
		{Name: "ws-002", Status: ww.StatusAvailable, Path: "/ws/ws-002",
			CreatedAt: created, UpdatedAt: now.Add(-3 * 24 * time.Hour)},
		// Freshly created and held: its age and its time held are the same
		// instant, which is why the table shows only one of them.
		{Name: "ws-003", Status: ww.StatusAcquired, Rev: "tsuoyxlzwvnr", Purpose: "new", Path: "/ws/ws-003",
			CreatedAt: now.Add(-9 * time.Second), AcquiredAt: now.Add(-9 * time.Second), UpdatedAt: now.Add(-8 * time.Second)},
		{Name: "ws-004", Status: ww.StatusAvailable, Path: "/ws/ws-004"},
	}

	var got [][]string
	for line := range strings.Lines(formatWorkspaceTable(items, now)) {
		got = append(got, strings.Fields(line))
	}
	want := [][]string{
		{"NAME", "STATUS", "FOR", "REV", "PURPOSE", "PATH"},
		{"ws-001", "acquired", "2h", "kmqpxlzwvnrt", "fix", "/ws/ws-001"},
		{"ws-002", "available", "3d", "-", "-", "/ws/ws-002"},
		{"ws-003", "acquired", "9s", "tsuoyxlzwvnr", "new", "/ws/ws-003"},
		{"ws-004", "available", "-", "-", "-", "/ws/ws-004"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("table:\n%s\nwant rows %q", formatWorkspaceTable(items, now), want)
	}
}

func TestNormalizeArgs(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "single-dash long flags",
			in:   []string{"acquire", "-purpose", "fix bug", "-rev", "trunk()"},
			want: []string{"acquire", "--purpose", "fix bug", "--rev", "trunk()"},
		},
		{
			name: "single-dash long flags with equals",
			in:   []string{"acquire", "-purpose=fix", "-rev=main"},
			want: []string{"acquire", "--purpose=fix", "--rev=main"},
		},
		{
			name: "bool flags with and without equals",
			in:   []string{"list", "-json", "-all", "-json=true", "-all=false"},
			want: []string{"list", "--json", "--all", "--json=true", "--all=false"},
		},
		{
			name: "help rewritten while -h preserved",
			in:   []string{"-help"},
			want: []string{"--help"},
		},
		{
			name: "short flags preserved",
			in:   []string{"-h"},
			want: []string{"-h"},
		},
		{
			name: "repo and -C",
			in:   []string{"-repo", "/tmp/r", "list", "-json"},
			want: []string{"--repo", "/tmp/r", "list", "--json"},
		},
		{
			name: "repo with equals",
			in:   []string{"-repo=/tmp/r", "list", "-all"},
			want: []string{"--repo=/tmp/r", "list", "--all"},
		},
		{
			name: "short -C value skipped even when flag-shaped",
			in:   []string{"-C", "-json", "list", "-all"},
			want: []string{"-C", "-json", "list", "--all"},
		},
		{
			name: "single-dash value-taking flag skips flag-shaped value",
			in:   []string{"acquire", "-purpose", "-json", "-rev", "-all"},
			want: []string{"acquire", "--purpose", "-json", "--rev", "-all"},
		},
		{
			name: "double-dash value-taking flag skips flag-shaped value",
			in:   []string{"acquire", "--purpose", "-json", "--rev", "-help"},
			want: []string{"acquire", "--purpose", "-json", "--rev", "-help"},
		},
		{
			name: "double-dash terminator stops rewriting",
			in:   []string{"exec", "-rev", "main", "-purpose", "run", "--", "go", "test", "-json", "-all", "-help"},
			want: []string{"exec", "--rev", "main", "--purpose", "run", "--", "go", "test", "-json", "-all", "-help"},
		},
		{
			name: "exec command positional arg stops rewriting without separator",
			in:   []string{"exec", "-rev", "main", "go", "test", "-json", "-help"},
			want: []string{"exec", "--rev", "main", "go", "test", "-json", "-help"},
		},
		{
			name: "root -repo before exec stops at child command",
			in:   []string{"-repo", "/r", "exec", "-purpose", "p", "mycmd", "-rev", "x", "-all"},
			want: []string{"--repo", "/r", "exec", "--purpose", "p", "mycmd", "-rev", "x", "-all"},
		},
		{
			name: "exec with -C before child command",
			in:   []string{"exec", "-C", "/r", "go", "test", "-json"},
			want: []string{"exec", "-C", "/r", "go", "test", "-json"},
		},
		{
			name: "unknown single-dash flags left untouched",
			in:   []string{"list", "-unknown"},
			want: []string{"list", "-unknown"},
		},
		{
			name: "release after separator",
			in:   []string{"release", "--", "-json"},
			want: []string{"release", "--", "-json"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeArgs(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Errorf("normalizeArgs(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Every non-hidden flag registered on rootCmd or any subcommand must appear in
// longFlags (with the right value-taking boolean) and any non-bool shorthand in
// shortValueFlags, so newly added flags never silently miss single-dash
// normalization.
func TestNormalizeArgs_CoversAllCommandFlags(t *testing.T) {
	checkFlag := func(cmdName string, f *pflag.Flag) {
		if f.Hidden {
			return
		}
		takesValue := f.NoOptDefVal == ""
		if len(f.Name) > 1 {
			got, ok := longFlags[f.Name]
			if !ok {
				t.Errorf("command %q flag --%s is missing from longFlags", cmdName, f.Name)
			} else if got != takesValue {
				t.Errorf("command %q flag --%s: longFlags[%q] = %v, want %v", cmdName, f.Name, f.Name, got, takesValue)
			}
		}
		if f.Shorthand != "" && takesValue {
			if !shortValueFlags["-"+f.Shorthand] {
				t.Errorf("command %q shorthand -%s (--%s) is missing from shortValueFlags", cmdName, f.Shorthand, f.Name)
			}
		}
	}

	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		cmd.InitDefaultHelpFlag()
		cmd.Flags().VisitAll(func(f *pflag.Flag) { checkFlag(cmd.Name(), f) })
		cmd.PersistentFlags().VisitAll(func(f *pflag.Flag) { checkFlag(cmd.Name(), f) })
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
}

// release accepts workspace paths (absolute, trailing slash, relative,
// symlinked, or subdirectories inside a workspace) from any directory,
// including outside any repository, and updates the workspace status to
// available in the state database.
func TestCLI_ReleaseByPath(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	outside := t.TempDir()

	ws1 := mustWW(t, repo, "acquire", "--purpose", "abs")
	ws2 := mustWW(t, repo, "acquire", "--purpose", "slash")
	ws3 := mustWW(t, repo, "acquire", "--purpose", "symlink")
	ws4 := mustWW(t, repo, "acquire", "--purpose", "rel")
	ws5 := mustWW(t, repo, "acquire", "--purpose", "subdir")

	// Absolute path from outside any repo.
	mustWW(t, outside, "release", ws1)
	if got := listWorkspaces(t, repo); got["ws-001"] != ww.StatusAvailable {
		t.Fatalf("after abs-path release: ws-001 = %s, want available", got["ws-001"])
	}

	// Trailing slash from outside any repo.
	mustWW(t, outside, "release", ws2+string(filepath.Separator))
	if got := listWorkspaces(t, repo); got["ws-002"] != ww.StatusAvailable {
		t.Fatalf("after trailing-slash release: ws-002 = %s, want available", got["ws-002"])
	}

	// Symlink path from outside any repo.
	link := filepath.Join(outside, "ws3-link")
	if err := os.Symlink(ws3, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	mustWW(t, outside, "release", link)
	if got := listWorkspaces(t, repo); got["ws-003"] != ww.StatusAvailable {
		t.Fatalf("after symlink release: ws-003 = %s, want available", got["ws-003"])
	}

	// Relative path from the workspaces parent directory (outside the repo).
	mustWW(t, filepath.Dir(ws4), "release", "./"+filepath.Base(ws4))
	if got := listWorkspaces(t, repo); got["ws-004"] != ww.StatusAvailable {
		t.Fatalf("after relative-path release: ws-004 = %s, want available", got["ws-004"])
	}

	// Subdirectory inside a workspace from outside any repo.
	ws5Sub := filepath.Join(ws5, "nested", "dir")
	if err := os.MkdirAll(ws5Sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if out := mustWW(t, outside, "release", ws5Sub); out != "released workspace ws-005" {
		t.Fatalf("release <ws>/sub printed %q, want 'released workspace ws-005'", out)
	}
	if got := listWorkspaces(t, repo); got["ws-005"] != ww.StatusAvailable {
		t.Fatalf("after subdir release: ws-005 = %s, want available", got["ws-005"])
	}

	// Re-acquire two workspaces to verify symlink-before-dotdot and missing-before-dotdot.
	held1 := mustWW(t, repo, "acquire", "--purpose", "held-1")
	held2 := mustWW(t, repo, "acquire", "--purpose", "held-2")
	held2Sub := filepath.Join(held2, "sub")
	if err := os.MkdirAll(held2Sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(held2Sub, filepath.Join(held1, "link")); err != nil {
		t.Fatal(err)
	}

	// ws-001/missing/.. fails without releasing ws-001.
	viaMissing := held1 + string(filepath.Separator) + "missing" + string(filepath.Separator) + ".."
	_, stderr, err := wwIn(t, outside, "release", viaMissing)
	if err == nil {
		t.Fatalf("release %q succeeded unexpectedly", viaMissing)
	}
	if strings.Contains(stderr, "Usage:") {
		t.Fatalf("stderr unexpectedly included usage dump:\n%s", stderr)
	}
	if got := listWorkspaces(t, repo); got[filepath.Base(held1)] != ww.StatusAcquired || got[filepath.Base(held2)] != ww.StatusAcquired {
		t.Fatalf("after missing/.. release: got %v, want both held", got)
	}

	// ws-001/link/.. follows link -> ws-002/sub -> ws-002, releasing ws-002 while keeping ws-001 acquired.
	viaLink := held1 + string(filepath.Separator) + "link" + string(filepath.Separator) + ".."
	mustWW(t, outside, "release", viaLink)
	if got := listWorkspaces(t, repo); got[filepath.Base(held1)] != ww.StatusAcquired || got[filepath.Base(held2)] != ww.StatusAvailable {
		t.Fatalf("after link/.. release: got %v, want %s acquired and %s available", got, filepath.Base(held1), filepath.Base(held2))
	}

	// Existing unmanaged directory, source repo, and nonexistent path all fail cleanly without usage dump.
	for _, tc := range []struct {
		name string
		arg  string
		want string
	}{
		{"unmanaged dir", outside, "workspace not found"},
		{"source repo", repo, "not inside a pool workspace"},
		{"nonexistent path", filepath.Join(outside, "not-a-workspace"), "resolve path"},
	} {
		_, stderr, err := wwIn(t, outside, "release", tc.arg)
		if err == nil {
			t.Fatalf("release %s (%q) succeeded", tc.name, tc.arg)
		}
		if !strings.Contains(stderr, tc.want) {
			t.Fatalf("release %s stderr = %q, want substring %q", tc.name, stderr, tc.want)
		}
		if strings.Contains(stderr, "Usage:") {
			t.Fatalf("release %s stderr unexpectedly included usage dump:\n%s", tc.name, stderr)
		}
	}
}

// Runtime and flag errors print the error without dumping Usage:, while
// explicit help flags still print full usage.
func TestCLI_SilenceUsage(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	outside := t.TempDir()

	for _, tc := range []struct {
		name string
		dir  string
		args []string
		want string
	}{
		{"missing purpose", repo, []string{"acquire"}, "purpose is required"},
		{"list outside repo", outside, []string{"list"}, "--repo/-C"},
		{"unknown flag", repo, []string{"list", "--bogus"}, "unknown flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := wwIn(t, tc.dir, tc.args...)
			if err == nil {
				t.Fatalf("expected error, got nil (stdout=%q stderr=%q)", stdout, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr = %q, want substring %q", stderr, tc.want)
			}
			if strings.Contains(stderr, "Usage:") || strings.Contains(stdout, "Usage:") {
				t.Fatalf("error output unexpectedly contained Usage:\nstdout: %s\nstderr: %s", stdout, stderr)
			}
		})
	}

	for _, args := range [][]string{{"-h"}, {"--help"}, {"-help"}, {"release", "-h"}} {
		stdout, stderr, err := wwIn(t, outside, args...)
		if err != nil {
			t.Fatalf("ww %v failed: %v (stderr=%q)", args, err, stderr)
		}
		if !strings.Contains(stdout, "Usage:") {
			t.Fatalf("ww %v stdout = %q, want Usage:", args, stdout)
		}
	}
}

// Single-dash long flags work across commands without altering child command
// flags under exec.
func TestCLI_SingleDashLongFlags(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	outside := t.TempDir()

	ws1 := mustWW(t, repo, "acquire", "-purpose", "single dash", "-rev", "root()")
	if filepath.Base(ws1) != "ws-001" {
		t.Fatalf("acquire gave %q, want ws-001", ws1)
	}

	raw := mustWW(t, outside, "-repo", repo, "list", "-json", "-all")
	var items []ww.Info
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatalf("decode json: %v (raw=%q)", err, raw)
	}
	if len(items) != 1 || items[0].Purpose != "single dash" {
		t.Fatalf("list items = %+v, want 1 item with purpose 'single dash'", items)
	}

	// Child flags after the command in exec are passed through unmodified,
	// both with and without "--".
	outWithSep := mustWW(t, repo, "exec", "-rev", "root()", "-purpose", "with sep", "--", "sh", "-c", `printf '%s' "$1"`, "_", "-json")
	if !strings.Contains(outWithSep, "-json") || strings.Contains(outWithSep, "--json") {
		t.Fatalf("exec with -- output = %q, want -json untouched", outWithSep)
	}
	outNoSep := mustWW(t, repo, "exec", "-rev", "root()", "-purpose", "no sep", "sh", "-c", `printf '%s' "$1"`, "_", "-json")
	if !strings.Contains(outNoSep, "-json") || strings.Contains(outNoSep, "--json") {
		t.Fatalf("exec without -- output = %q, want -json untouched", outNoSep)
	}
}

// -C / --repo targets a repository or workspace from any working directory.
func TestCLI_RepoFlag(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	outside := t.TempDir()

	ws1 := mustWW(t, outside, "-C", repo, "acquire", "--purpose", "via -C")
	ws2 := mustWW(t, outside, "acquire", "--repo", repo, "--purpose", "via --repo")

	for _, args := range [][]string{
		{"-C", repo, "list", "--json"},
		{"list", "-C", repo, "--json"},
		{"list", "--repo", repo, "--json"},
	} {
		var items []ww.Info
		if err := json.Unmarshal([]byte(mustWW(t, outside, args...)), &items); err != nil {
			t.Fatalf("ww %v decode: %v", args, err)
		}
		if len(items) != 2 {
			t.Fatalf("ww %v returned %d items, want 2", args, len(items))
		}
	}

	// Release by name using -C from outside the repo.
	if out := mustWW(t, outside, "release", "-C", repo, filepath.Base(ws1)); out != "released workspace ws-001" {
		t.Fatalf("release -C printed %q", out)
	}
	// Bare release targeting a pool workspace via --repo.
	if out := mustWW(t, outside, "release", "--repo", ws2); out != "released workspace ws-002" {
		t.Fatalf("release --repo ws2 printed %q", out)
	}
	if got := listWorkspaces(t, repo); got["ws-001"] != ww.StatusAvailable || got["ws-002"] != ww.StatusAvailable {
		t.Fatalf("after releases: got %v, want both available", got)
	}

	// -C resolves symlinks before ".." and rejects nonexistent intermediate segments.
	re1 := mustWW(t, outside, "-C", repo, "acquire", "--purpose", "symlink-1")
	re2 := mustWW(t, outside, "-C", repo, "acquire", "--purpose", "symlink-2")
	re2Sub := filepath.Join(re2, "sub")
	if err := os.MkdirAll(re2Sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(re2Sub, filepath.Join(re1, "link")); err != nil {
		t.Fatal(err)
	}
	viaMissing := re1 + string(filepath.Separator) + "missing" + string(filepath.Separator) + ".."
	if _, _, err := wwIn(t, outside, "-C", viaMissing, "release"); err == nil {
		t.Fatalf("-C %q release succeeded unexpectedly", viaMissing)
	}
	viaLink := re1 + string(filepath.Separator) + "link" + string(filepath.Separator) + ".."
	if out := mustWW(t, outside, "-C", viaLink, "release"); out != "released workspace "+filepath.Base(re2) {
		t.Fatalf("-C %q release printed %q, want %s", viaLink, out, filepath.Base(re2))
	}
	if got := listWorkspaces(t, repo); got[filepath.Base(re1)] != ww.StatusAcquired || got[filepath.Base(re2)] != ww.StatusAvailable {
		t.Fatalf("after -C link/.. release: got %v, want %s acquired and %s available", got, filepath.Base(re1), filepath.Base(re2))
	}
	mustWW(t, outside, "release", re1)

	// exec with -C from outside the repo.
	out := mustWW(t, outside, "exec", "-C", repo, "--", "sh", "-c", "printf ok")
	if !strings.Contains(out, "ok") {
		t.Fatalf("exec -C output = %q, want ok", out)
	}

	// destroy-all with -C from outside the repo.
	mustWW(t, outside, "-C", repo, "destroy-all")
	if got := listWorkspaces(t, repo); len(got) != 0 {
		t.Fatalf("after destroy-all -C: got %v, want none", got)
	}
}

// On a stale workspace, revisions that do not reference @ (such as trunk() or
// main) succeed, while revisions that reference @ fail with an actionable hint
// pointing at jj workspace update-stale or --rev trunk().
func TestCLI_StaleWorkingCopy(t *testing.T) {
	home := isolate(t)
	repo := initRepo(t, home)
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runIn(t, repo, "jj", "describe", "-m", "add f")
	runIn(t, repo, "jj", "bookmark", "create", "main", "-r", "@")
	runIn(t, repo, "jj", "new")

	ws1 := mustWW(t, repo, "acquire", "--purpose", "will-stale", "--rev", "main")
	// Rebase ws-001@ onto root() from the source repo so ws1 becomes stale.
	runIn(t, repo, "jj", "rebase", "-r", "ws-001@", "-d", "root()")

	// Confirm ws1 really is stale before asserting ww's behavior on it.
	cmd := exec.Command("jj", "log", "--no-graph", "-r", "@", "-T", "change_id")
	cmd.Dir = ws1
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(strings.ToLower(string(out)), "stale") {
		t.Fatalf("expected ws1 to be stale, err=%v out=%q", err, out)
	}

	// Non-@ revisions succeed from the stale workspace.
	ws2 := mustWW(t, ws1, "acquire", "--rev", "trunk()", "--purpose", "trunk from stale")
	if filepath.Base(ws2) != "ws-002" {
		t.Fatalf("acquire --rev trunk() gave %q, want ws-002", ws2)
	}

	ws3 := mustWW(t, ws1, "acquire", "--rev", "main", "--purpose", "main from stale")
	if got := runIn(t, ws3, "jj", "log", "--no-graph", "-r", "@-", "-T", "description"); got != "add f" {
		t.Fatalf("acquire --rev main parent description = %q, want 'add f'", got)
	}

	mustWW(t, ws1, "exec", "--rev", "trunk()", "--purpose", "exec from stale", "--", "true")

	// @ revisions fail with a shell-safe hint and no usage dump.
	for _, tc := range []struct {
		name      string
		dir       string
		args      []string
		wantDirIn bool
	}{
		{"explicit at", ws1, []string{"acquire", "--rev", "@", "--purpose", "explicit at"}, false},
		{"default at", ws1, []string{"acquire", "--purpose", "default at"}, false},
		{"via -C", repo, []string{"-C", ws1, "acquire", "--purpose", "stale via -C"}, true},
	} {
		_, stderr, err := wwIn(t, tc.dir, tc.args...)
		if err == nil {
			t.Fatalf("ww %v (%s) succeeded unexpectedly", tc.args, tc.name)
		}
		if strings.Count(stderr, "jj workspace update-stale") != 1 {
			t.Fatalf("ww %v (%s) stderr = %q, want jj's update-stale hint once (not duplicated)", tc.args, tc.name, stderr)
		}
		if !strings.Contains(stderr, "--rev 'trunk()'") {
			t.Fatalf("ww %v (%s) stderr = %q, want shell-quoted --rev 'trunk()' hint", tc.args, tc.name, stderr)
		}
		if tc.wantDirIn && !strings.Contains(stderr, filepath.Base(ws1)) {
			t.Fatalf("ww %v (%s) stderr = %q, want target directory path named", tc.args, tc.name, stderr)
		}
		if strings.Contains(stderr, "Usage:") {
			t.Fatalf("ww %v (%s) stderr unexpectedly contained Usage:\n%s", tc.args, tc.name, stderr)
		}
	}
}
