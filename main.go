// Package main implements the ww CLI tool for workspace pool management.
package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"monks.co/pkg/jj"
	"monks.co/ww/ww"
)

func main() {
	rootCmd.SetArgs(normalizeArgs(os.Args[1:]))
	if err := rootCmd.Execute(); err != nil {
		if exitErr, ok := errors.AsType[interface {
			error
			ExitCode() int
		}](err); ok {
			os.Exit(exitErr.ExitCode())
		}
		os.Exit(1)
	}
}

var rootCmd = &cobra.Command{
	Use:          "ww",
	Short:        "Workspace pool management for jujutsu repositories",
	SilenceUsage: true,
}

// Flag variables.
var (
	repoFlag       string
	acquireRev     string
	acquirePurpose string
	execRev        string
	execPurpose    string
	listJSON       bool
	listAll        bool
)

// longFlags lists every long flag accepted by ww and its subcommands, mapped
// to whether it consumes the following argument when given without "=".
var longFlags = map[string]bool{
	"help":    false,
	"repo":    true,
	"rev":     true,
	"purpose": true,
	"json":    false,
	"all":     false,
}

// shortValueFlags lists single-letter flags that consume the following
// argument when given without "=".
var shortValueFlags = map[string]bool{
	"-C": true,
}

// normalizeArgs rewrites single-dash long flags (such as -purpose, -rev,
// -json, -all, -help, -repo) to standard double-dash form for pflag/cobra.
//
// Rewriting stops at "--", skips flag values so a value that looks like a flag
// is never altered, and stops at the command argument of "exec" so flags
// intended for the child command are left untouched.
func normalizeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	var subcmd string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if subcmd == "exec" && (!strings.HasPrefix(arg, "-") || arg == "-") {
			out = append(out, args[i:]...)
			break
		}
		if shortValueFlags[arg] {
			out = append(out, arg)
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, _, hasEq := strings.Cut(arg[2:], "=")
			out = append(out, arg)
			if !hasEq && longFlags[name] && i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 2 {
			name, _, hasEq := strings.Cut(arg[1:], "=")
			if takesValue, ok := longFlags[name]; ok {
				out = append(out, "-"+arg)
				if !hasEq && takesValue && i+1 < len(args) {
					i++
					out = append(out, args[i])
				}
				continue
			}
		}
		if subcmd == "" && (!strings.HasPrefix(arg, "-") || arg == "-") {
			subcmd = arg
		}
		out = append(out, arg)
	}
	return out
}

// isPathArg reports whether a release argument looks like a filesystem path
// rather than a workspace name.
func isPathArg(arg string) bool {
	return filepath.IsAbs(arg) ||
		strings.ContainsRune(arg, os.PathSeparator) ||
		strings.ContainsRune(arg, '/') ||
		arg == "." ||
		arg == ".."
}

// resolveRealPath resolves symlinks and relative segments in p without
// lexically collapsing ".." first. Unlike calling filepath.Abs before
// filepath.EvalSymlinks, "ws-001/link/.." follows "link" before applying ".."
// and "ws-001/missing/.." fails instead of collapsing to "ws-001".
func resolveRealPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("path is empty")
	}
	raw := p
	if !filepath.IsAbs(raw) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		realCwd, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			return "", err
		}
		raw = realCwd + string(os.PathSeparator) + raw
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

var acquireCmd = &cobra.Command{
	Use:   "acquire",
	Short: "Acquire an available workspace or create a new one",
	RunE:  runAcquire,
}

var releaseCmd = &cobra.Command{
	Use:   "release [name-or-path...]",
	Short: "Release one or more acquired workspaces back to the pool",
	Long: `Release one or more acquired workspaces back to the pool.

Arguments may be workspace names (such as ws-001, resolved within the current
or --repo repository) or paths to a workspace or a subdirectory inside one
(such as /path/to/ws-001 or ./ws-001/sub, which work from any directory, even
outside a repository). With no arguments, releases the pool workspace
containing the current or --repo directory.`,
	RunE: runRelease,
}

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List all workspaces for the current repo",
	RunE:  runList,
}

var execCmd = &cobra.Command{
	Use:   "exec [flags] [--] <command> [args...]",
	Short: "Run a command in an acquired workspace",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runExec,
}

var destroyAllCmd = &cobra.Command{
	Use:   "destroy-all",
	Short: "Destroy all workspaces for the current repository",
	RunE:  runDestroyAll,
}

func init() {
	rootCmd.AddCommand(acquireCmd, releaseCmd, listCmd, execCmd, destroyAllCmd)

	rootCmd.PersistentFlags().StringVarP(&repoFlag, "repo", "C", "", "Repository or workspace directory (default: current directory)")
	acquireCmd.Flags().StringVar(&acquireRev, "rev", "@", "Revision to base the new change on")
	acquireCmd.Flags().StringVar(&acquirePurpose, "purpose", "", "Purpose for acquiring the workspace")
	execCmd.Flags().SetInterspersed(false)
	execCmd.Flags().StringVar(&execRev, "rev", "@", "Revision to base the new change on")
	execCmd.Flags().StringVar(&execPurpose, "purpose", "", "Purpose for acquiring the workspace (defaults to \"exec: <command>\")")
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output as JSON")
	listCmd.Flags().BoolVar(&listAll, "all", false, "Show all workspaces including non-active ones")
}

// here is where the target directory sits relative to the pool.
type here struct {
	ww.Location
	dir string
}

// locate resolves the target directory (--repo / -C, or the current working
// directory) against the pool. Every command keys the pool on the source repo,
// which inside a pool workspace is the repo the workspace came from, not the
// workspace jj reports as its root.
func locate(pool *ww.Pool) (here, error) {
	dir := repoFlag
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return here{}, fmt.Errorf("get working directory: %w", err)
		}
	} else {
		var err error
		dir, err = resolveRealPath(dir)
		if err != nil {
			return here{}, fmt.Errorf("resolve --repo %s: %w", repoFlag, err)
		}
	}
	loc, err := pool.Locate(dir)
	if err != nil {
		if repoFlag == "" && errors.Is(err, ww.ErrWorkspaceRootNotFound) {
			return here{}, fmt.Errorf("%w (use --repo/-C to target a repository)", err)
		}
		return here{}, err
	}
	return here{Location: loc, dir: dir}, nil
}

func withPool(fn func(pool *ww.Pool, h here) error) error {
	pool, err := ww.Open()
	if err != nil {
		return err
	}
	defer pool.Close()

	h, err := locate(pool)
	if err != nil {
		return err
	}
	return fn(pool, h)
}

// rev pins a --rev revset to the change it names where it was typed.
//
// Acquire resolves a revision in the source repo, where @ is the source
// repo's working copy. Typed inside a pool workspace, @ means that
// workspace's working copy, as it does to jj there, so the revset is resolved
// here first and passed on as change_id(<id>), keeping mutable changes pinned
// across rewrites and out of Acquire's bare-change-ID fallback. exactly()
// turns a revset naming several revisions into an error rather than a merge.
//
// Revisions that do not reference @ (such as trunk() or main) are resolved
// with --ignore-working-copy via ResolveChangeID, so a stale working copy does
// not block them and no working-copy snapshot is taken. Revisions that do
// reference @ snapshot the working copy via ChangeIDAt; if the working copy is
// stale, the error adds a shell-safe hint naming a non-@ alternative.
func (h here) rev(rev string) (string, error) {
	if !ww.RevReferencesWorkingCopy(rev) {
		if h.Workspace == "" {
			return rev, nil
		}
		id, err := jj.New().ResolveChangeID(h.dir, rev)
		if err != nil {
			return "", fmt.Errorf("resolve --rev %s in workspace %s: %w", rev, h.Workspace, err)
		}
		return "change_id(" + id + ")", nil
	}

	id, err := jj.New().ChangeIDAt(h.dir, "exactly("+rev+", 1)")
	if err != nil {
		where := h.dir
		if h.Workspace != "" {
			where = "workspace " + h.Workspace
		}
		if jj.IsStaleWorkingCopy(err) {
			if repoFlag != "" {
				return "", fmt.Errorf("working copy at %s is stale; pass a --rev that doesn't reference @ (such as --rev 'trunk()'): %w", h.dir, err)
			}
			return "", fmt.Errorf("working copy is stale; pass a --rev that doesn't reference @ (such as --rev 'trunk()'): %w", err)
		}
		return "", fmt.Errorf("resolve --rev %s in %s: %w", rev, where, err)
	}
	return "change_id(" + id + ")", nil
}

func runAcquire(cmd *cobra.Command, args []string) error {
	if err := ww.ValidateAcquirePurpose(acquirePurpose); err != nil {
		return err
	}
	return withPool(func(pool *ww.Pool, h here) error {
		rev, err := h.rev(acquireRev)
		if err != nil {
			return err
		}

		wsPath, err := pool.Acquire(h.Repo, ww.AcquireOptions{
			Rev:     rev,
			Purpose: acquirePurpose,
		})
		if err != nil {
			return fmt.Errorf("acquire workspace: %w", err)
		}

		fmt.Println(wsPath)
		return nil
	})
}

func runRelease(cmd *cobra.Command, args []string) error {
	pool, err := ww.Open()
	if err != nil {
		return err
	}
	defer pool.Close()

	var (
		located here
		hasLoc  bool
	)
	getLoc := func() (here, error) {
		if !hasLoc {
			var err error
			located, err = locate(pool)
			if err != nil {
				return here{}, err
			}
			hasLoc = true
		}
		return located, nil
	}

	// With no arguments, release the workspace the target directory is in.
	if len(args) == 0 {
		h, err := getLoc()
		if err != nil {
			return err
		}
		if h.Workspace == "" {
			return fmt.Errorf("%s is not inside a pool workspace; name the workspaces to release", h.dir)
		}
		if err := pool.ReleaseByName(h.Repo, h.Workspace); err != nil {
			return err
		}
		fmt.Printf("released workspace %s\n", h.Workspace)
		return nil
	}

	for _, arg := range args {
		if isPathArg(arg) {
			resolved, err := resolveRealPath(arg)
			if err != nil {
				return fmt.Errorf("resolve path %s: %w", arg, err)
			}
			loc, err := pool.Locate(resolved)
			if err != nil {
				if errors.Is(err, ww.ErrWorkspaceRootNotFound) {
					return fmt.Errorf("workspace not found: %s", arg)
				}
				return err
			}
			if loc.Workspace == "" {
				return fmt.Errorf("workspace not found: %s is not inside a pool workspace", arg)
			}
			if err := pool.ReleaseByName(loc.Repo, loc.Workspace); err != nil {
				return err
			}
			fmt.Printf("released workspace %s\n", loc.Workspace)
			continue
		}

		h, err := getLoc()
		if err != nil {
			return err
		}
		if err := pool.ReleaseByName(h.Repo, arg); err != nil {
			return err
		}
		fmt.Printf("released workspace %s\n", arg)
	}
	return nil
}

func runList(cmd *cobra.Command, args []string) error {
	return withPool(func(pool *ww.Pool, h here) error {
		items, err := pool.List(h.Repo)
		if err != nil {
			return fmt.Errorf("list workspaces: %w", err)
		}

		items = filterWorkspaceList(items, listAll)

		if listJSON {
			enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  "), json.Deterministic(true))
			return json.MarshalEncode(enc, items)
		}

		if len(items) == 0 {
			fmt.Println("No workspaces found for this repository.")
			return nil
		}

		fmt.Print(formatWorkspaceTable(items, time.Now()))
		return nil
	})
}

func filterWorkspaceList(items []ww.Info, includeAll bool) []ww.Info {
	if includeAll {
		return items
	}

	filtered := make([]ww.Info, 0, len(items))
	for _, item := range items {
		switch item.Status {
		case ww.StatusAcquired, ww.StatusAvailable:
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func runExec(cmd *cobra.Command, args []string) error {
	return withPool(func(pool *ww.Pool, h here) error {
		rev, err := h.rev(execRev)
		if err != nil {
			return err
		}

		purpose := execPurpose
		if purpose == "" {
			purpose = "exec: " + args[0]
		}

		wsPath, err := pool.Acquire(h.Repo, ww.AcquireOptions{
			Rev:     rev,
			Purpose: purpose,
		})
		if err != nil {
			return fmt.Errorf("acquire workspace: %w", err)
		}
		defer pool.Release(wsPath)

		c := exec.Command(args[0], args[1:]...)
		c.Dir = wsPath

		// Use a PTY so interactive programs see a terminal.
		ptmx, err := pty.Start(c)
		if err != nil {
			return fmt.Errorf("start command: %w", err)
		}
		defer ptmx.Close()

		// Handle window size changes.
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGWINCH)
		go func() {
			for range ch {
				_ = pty.InheritSize(os.Stdin, ptmx)
			}
		}()
		// Set initial size.
		_ = pty.InheritSize(os.Stdin, ptmx)

		// Put stdin into raw mode so keystrokes pass through.
		oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err == nil {
			defer term.Restore(int(os.Stdin.Fd()), oldState)
		}

		// Copy stdin->pty and pty->stdout concurrently.
		outDone := make(chan struct{})
		go func() {
			_, _ = io.Copy(ptmx, os.Stdin)
		}()
		go func() {
			defer close(outDone)
			_, _ = io.Copy(os.Stdout, ptmx)
		}()

		// Wait for the command to finish.
		cmdErr := c.Wait()

		// Wait for all output to be copied before returning.
		<-outDone

		// Stop relaying signals.
		signal.Stop(ch)
		close(ch)

		if cmdErr != nil {
			if exitErr, ok := errors.AsType[*exec.ExitError](cmdErr); ok {
				return exitError{code: exitErr.ExitCode()}
			}
			return cmdErr
		}
		return nil
	})
}

func runDestroyAll(cmd *cobra.Command, args []string) error {
	return withPool(func(pool *ww.Pool, h here) error {
		// It would delete the workspace it runs in, along with every other
		// session's, with no way back; asking for it from inside one is far more
		// likely an agent's mistake than the operator's intent.
		if h.Workspace != "" {
			return fmt.Errorf("inside pool workspace %s, which destroy-all would delete; run it from the source repo, %s", h.Workspace, h.Repo)
		}
		// Check the caller's actual working directory even when --repo / -C
		// points elsewhere, so -C cannot bypass the guard from inside a
		// pool workspace.
		if repoFlag != "" {
			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}
			if cwdLoc, err := pool.Locate(cwd); err == nil && cwdLoc.Workspace != "" {
				return fmt.Errorf("inside pool workspace %s, which destroy-all would delete; run it from the source repo, %s", cwdLoc.Workspace, h.Repo)
			}
		}

		return pool.DestroyAll(h.Repo)
	})
}

// exitError wraps an exit code for propagation through cobra.
type exitError struct {
	code int
	err  error
}

func (e exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit %d", e.code)
}

func (e exitError) ExitCode() int {
	return e.code
}

func (e exitError) Unwrap() error {
	return e.err
}

// Table formatting helpers.

// formatWorkspaceTable renders the pool as `ww list` prints it. Its one
// duration column, FOR, is how long each workspace has been in its status —
// held since its acquire, parked since its release — which is the question a
// pool listing answers. A workspace's age since creation is left to --json: a
// pooled workspace was created whenever the pool last grew, which says nothing
// about whoever holds it now, and on a workspace still held by the acquire
// that created it the two would be the same number.
func formatWorkspaceTable(items []ww.Info, now time.Time) string {
	headers := []string{"NAME", "STATUS", "FOR", "REV", "PURPOSE", "PATH"}
	rows := make([][]string, 0, len(items))
	for _, item := range items {
		purpose := item.Purpose
		if purpose == "" {
			purpose = "-"
		}

		rev := item.Rev
		if rev == "" {
			rev = "-"
		}

		rows = append(rows, []string{
			item.Name,
			string(item.Status),
			formatWorkspaceFor(item, now),
			rev,
			truncateTableCell(purpose),
			truncateTableCell(item.Path),
		})
	}

	return formatTable(headers, rows)
}

// formatWorkspaceFor is the FOR cell: the time since the workspace entered its
// status, or "-" when the pool recorded no instant for it.
func formatWorkspaceFor(item ww.Info, now time.Time) string {
	since := item.Since()
	if since.IsZero() {
		return "-"
	}
	return formatDurationShort(now.Sub(since))
}

// formatDurationShort returns a compact human-readable duration like "5m", "2h", "3d".
func formatDurationShort(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// formatTable renders a simple column-aligned text table.
func formatTable(headers []string, rows [][]string) string {
	if len(headers) == 0 {
		return ""
	}

	// Calculate column widths.
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len(h)
	}
	for _, row := range rows {
		for i, cell := range row {
			if i < len(widths) && len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}

	var sb strings.Builder

	// Header row.
	for i, h := range headers {
		if i > 0 {
			sb.WriteString("  ")
		}
		sb.WriteString(h)
		if i < len(headers)-1 {
			sb.WriteString(strings.Repeat(" ", widths[i]-len(h)))
		}
	}
	sb.WriteString("\n")

	// Data rows.
	for _, row := range rows {
		for i, cell := range row {
			if i >= len(widths) {
				break
			}
			if i > 0 {
				sb.WriteString("  ")
			}
			sb.WriteString(cell)
			if i < len(row)-1 && i < len(widths)-1 {
				sb.WriteString(strings.Repeat(" ", widths[i]-len(cell)))
			}
		}
		sb.WriteString("\n")
	}

	return sb.String()
}

// truncateTableCell truncates strings longer than 40 characters.
func truncateTableCell(s string) string {
	const maxLen = 40
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
