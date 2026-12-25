package ww

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"monks.co/ww/ww/internal/db"
	"monks.co/ww/ww/internal/paths"
)

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

func (s *Store) GetOrCreateRepoName(sourcePath string) (string, error) {
	return db.GetOrCreateRepoName(s.db, sourcePath)
}

func (s *Store) WorkspaceAt(wsPath string) (name, storedPath, sourcePath string, found bool, err error) {
	return db.WorkspaceAt(s.db, wsPath)
}

func (s *Store) FindAvailableWorkspace(repoName string) (*WorkspaceInfo, error) {
	row := s.db.QueryRow(`SELECT name, path, purpose, rev, status, acquired_by_pid,
		provisioned, created_at, updated_at, acquired_at
		FROM workspaces WHERE repo = ? AND status = ?
		ORDER BY name LIMIT 1;`, repoName, StatusAvailable)

	ws, err := scanWorkspace(row, repoName, false)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("find available workspace: %w", err)
	}

	return ws, nil
}

// AcquireAvailableWorkspace claims the first available workspace for an
// acquire, stamping its purpose, revision, holder, and acquire instant. It
// leaves created_at alone: a workspace is created once, by InsertWorkspace,
// however many times it is acquired. Nil means none is available.
func (s *Store) AcquireAvailableWorkspace(repoName string, ws WorkspaceInfo) (*WorkspaceInfo, error) {
	return s.claimAvailable(repoName, `(
			SELECT name FROM workspaces WHERE repo = ? AND status = ?
			ORDER BY name LIMIT 1
		)`, []any{repoName, StatusAvailable}, ws)
}

// AcquireNamedWorkspace is AcquireAvailableWorkspace for the one workspace
// called name, in one statement, so of two callers after it one gets it.
// ErrWorkspaceAcquired means it is out, and names what for;
// ErrWorkspaceNotFound that the pool has no such workspace.
func (s *Store) AcquireNamedWorkspace(repoName, name string, ws WorkspaceInfo) (*WorkspaceInfo, error) {
	claimed, err := s.claimAvailable(repoName, `?`, []any{name}, ws)
	if err != nil || claimed != nil {
		return claimed, err
	}
	var purpose string
	err = s.db.QueryRow(`SELECT purpose FROM workspaces WHERE repo = ? AND name = ?;`, repoName, name).Scan(&purpose)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrWorkspaceNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("acquire workspace %s: %w", name, err)
	}
	return nil, fmt.Errorf("%w: %s is held for %q", ErrWorkspaceAcquired, name, purpose)
}

// claimAvailable marks the available workspace that nameExpr (with its
// arguments) selects acquired, as ws describes; nil when it selects none.
func (s *Store) claimAvailable(repoName, nameExpr string, nameArgs []any, ws WorkspaceInfo) (*WorkspaceInfo, error) {
	args := []any{
		ws.Purpose,
		ws.Rev,
		ws.Status,
		sqlNullInt(ws.AcquiredByPID),
		formatWorkspaceTime(ws.UpdatedAt),
		formatOptionalWorkspaceTime(ws.AcquiredAt),
		repoName,
	}
	args = append(args, nameArgs...)
	args = append(args, StatusAvailable)
	row := s.db.QueryRow(`UPDATE workspaces
		SET purpose = ?, rev = ?, status = ?, acquired_by_pid = ?,
			updated_at = ?, acquired_at = ?
		WHERE repo = ? AND name = `+nameExpr+` AND status = ?
		RETURNING name, path, purpose, rev, status, acquired_by_pid,
			provisioned, created_at, updated_at, acquired_at;`, args...)

	updated, err := scanWorkspace(row, repoName, false)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("acquire available workspace: %w", err)
	}

	return updated, nil
}

func (s *Store) InsertWorkspace(ws WorkspaceInfo) error {
	_, err := s.db.Exec(`INSERT INTO workspaces (
		repo, name, path, purpose, rev, status, acquired_by_pid, provisioned,
		created_at, updated_at, acquired_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		ws.Repo,
		ws.Name,
		ws.Path,
		ws.Purpose,
		ws.Rev,
		ws.Status,
		sqlNullInt(ws.AcquiredByPID),
		boolToSQLite(ws.Provisioned),
		formatWorkspaceTime(ws.CreatedAt),
		formatWorkspaceTime(ws.UpdatedAt),
		formatOptionalWorkspaceTime(ws.AcquiredAt),
	)
	if err != nil {
		return fmt.Errorf("insert workspace: %w", err)
	}
	return nil
}

func (s *Store) ListWorkspaces(repoName string) ([]WorkspaceInfo, error) {
	return s.queryWorkspaces(repoName, "list workspaces")
}

func (s *Store) queryWorkspaces(repoName, errCtx string) ([]WorkspaceInfo, error) {
	rows, err := s.db.Query(`SELECT name, path, purpose, rev, status, acquired_by_pid,
		provisioned, created_at, updated_at, acquired_at
		FROM workspaces WHERE repo = ?;`, repoName)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", errCtx, err)
	}
	defer rows.Close()

	var items []WorkspaceInfo
	for rows.Next() {
		ws, err := scanWorkspace(rows, repoName, true)
		if err != nil {
			return nil, err
		}
		items = append(items, *ws)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", errCtx, err)
	}
	return items, nil
}

func (s *Store) UpdateWorkspaceRevision(repoName, name, rev string, updatedAt time.Time) error {
	_, err := s.db.Exec(`UPDATE workspaces
		SET rev = ?, updated_at = ?
		WHERE repo = ? AND name = ?;`,
		rev,
		formatWorkspaceTime(updatedAt),
		repoName,
		name,
	)
	if err != nil {
		return fmt.Errorf("update workspace rev: %w", err)
	}
	return nil
}

// SetWorkspacePurpose rewrites the purpose of the acquired workspace at
// wsPath from one purpose to another, leaving its acquire alone. A row
// that is not acquired, or not there, is ErrWorkspaceNotAcquired: a
// parked row's purpose is empty by definition, and writing one would make
// it look held. An acquired row held for anything but from is
// ErrPurposeChanged.
func (s *Store) SetWorkspacePurpose(wsPath, from, to string, updatedAt time.Time) error {
	path := paths.NormalizePath(wsPath)
	result, err := s.db.Exec(`UPDATE workspaces
		SET purpose = ?, updated_at = ?
		WHERE path = ? AND status = ? AND purpose = ?;`,
		to, formatWorkspaceTime(updatedAt), path, StatusAcquired, from)
	if err != nil {
		return fmt.Errorf("set workspace purpose: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set workspace purpose: %w", err)
	}
	if rows > 0 {
		return nil
	}
	var acquired int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM workspaces WHERE path = ? AND status = ?;`, path, StatusAcquired).Scan(&acquired); err != nil {
		return fmt.Errorf("set workspace purpose: %w", err)
	}
	if acquired == 0 {
		return fmt.Errorf("%w: %s", ErrWorkspaceNotAcquired, wsPath)
	}
	return fmt.Errorf("%w: %s is not held for %q", ErrPurposeChanged, wsPath, from)
}

func (s *Store) MarkWorkspaceProvisioned(repoName, name string) error {
	_, err := s.db.Exec(`UPDATE workspaces
		SET provisioned = 1
		WHERE repo = ? AND name = ?;`, repoName, name)
	if err != nil {
		return fmt.Errorf("mark workspace provisioned: %w", err)
	}
	return nil
}

func (s *Store) ReleaseWorkspace(wsPath string, updatedAt time.Time) error {
	result, err := s.db.Exec(`UPDATE workspaces
		SET status = ?, purpose = '', rev = '', acquired_by_pid = NULL, acquired_at = '', updated_at = ?
		WHERE path = ?;`, StatusAvailable, formatWorkspaceTime(updatedAt), paths.NormalizePath(wsPath))
	if err != nil {
		return fmt.Errorf("release workspace: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("release workspace: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("workspace not found: %s", wsPath)
	}
	return nil
}

func (s *Store) GetWorkspaceByName(repoName, name string) (*WorkspaceInfo, error) {
	row := s.db.QueryRow(`SELECT name, path, purpose, rev, status, acquired_by_pid,
		provisioned, created_at, updated_at, acquired_at
		FROM workspaces WHERE repo = ? AND name = ?;`, repoName, name)

	ws, err := scanWorkspace(row, repoName, false)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("workspace not found: %s", name)
		}
		return nil, fmt.Errorf("get workspace: %w", err)
	}
	return ws, nil
}

func (s *Store) DeleteWorkspace(repoName, name string) error {
	result, err := s.db.Exec("DELETE FROM workspaces WHERE repo = ? AND name = ?;", repoName, name)
	if err != nil {
		return fmt.Errorf("delete workspace: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete workspace: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("workspace not found: %s", name)
	}
	return nil
}

func (s *Store) DeleteWorkspaces(repoName string) ([]WorkspaceInfo, string, error) {
	items, err := s.queryWorkspaces(repoName, "load workspaces")
	if err != nil {
		return nil, "", err
	}

	var sourcePath string
	row := s.db.QueryRow("SELECT source_path FROM repos WHERE name = ?;", repoName)
	if err := row.Scan(&sourcePath); err != nil {
		if err != sql.ErrNoRows {
			return nil, "", fmt.Errorf("load repo path: %w", err)
		}
	}

	if _, err := s.db.Exec("DELETE FROM workspaces WHERE repo = ?;", repoName); err != nil {
		return nil, "", fmt.Errorf("delete workspaces: %w", err)
	}

	return items, sourcePath, nil
}

func (s *Store) NextWorkspaceName(repoName string) (string, error) {
	rows, err := s.db.Query("SELECT name FROM workspaces WHERE repo = ?;", repoName)
	if err != nil {
		return "", fmt.Errorf("next workspace name: %w", err)
	}
	defer rows.Close()

	maxNum := 0
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", fmt.Errorf("next workspace name: %w", err)
		}
		var num int
		if _, err := fmt.Sscanf(name, "ws-%d", &num); err == nil {
			if num > maxNum {
				maxNum = num
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("next workspace name: %w", err)
	}

	return fmt.Sprintf("ws-%03d", maxNum+1), nil
}

func scanWorkspace(scanner interface{ Scan(...any) error }, repoName string, wrapScanErr bool) (*WorkspaceInfo, error) {
	var (
		ws          = WorkspaceInfo{Repo: repoName}
		status      string
		acquiredBy  sql.NullInt64
		provisioned int
		createdAt   string
		updatedAt   string
		acquiredAt  string
	)
	if err := scanner.Scan(
		&ws.Name,
		&ws.Path,
		&ws.Purpose,
		&ws.Rev,
		&status,
		&acquiredBy,
		&provisioned,
		&createdAt,
		&updatedAt,
		&acquiredAt,
	); err != nil {
		if wrapScanErr {
			return nil, fmt.Errorf("scan workspace: %w", err)
		}
		return nil, err
	}

	var err error
	if ws.CreatedAt, err = parseWorkspaceTime(createdAt); err != nil {
		return nil, fmt.Errorf("scan workspace created_at: %w", err)
	}
	if ws.UpdatedAt, err = parseWorkspaceTime(updatedAt); err != nil {
		return nil, fmt.Errorf("scan workspace updated_at: %w", err)
	}
	if ws.AcquiredAt, err = parseWorkspaceTime(acquiredAt); err != nil {
		return nil, fmt.Errorf("scan workspace acquired_at: %w", err)
	}

	ws.Path = paths.NormalizePath(ws.Path)
	ws.Status = Status(status)
	if ws.Status == "" {
		ws.Status = StatusAvailable
	}
	ws.Provisioned = provisioned == 1
	if acquiredBy.Valid {
		ws.AcquiredByPID = int(acquiredBy.Int64)
	}
	return &ws, nil
}

func parseWorkspaceTime(value string) (time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, value)
}

func formatWorkspaceTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func formatOptionalWorkspaceTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func boolToSQLite(value bool) int {
	if value {
		return 1
	}
	return 0
}

func sqlNullInt(value int) any {
	if value == 0 {
		return nil
	}
	return value
}
