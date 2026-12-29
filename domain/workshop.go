package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// WorkshopHookDigestDomain domain-separates Bench hook code SHA-256 digests
	// used for local trust records in marasi.db.
	WorkshopHookDigestDomain = "marasi-workshop-hook-v1\n"

	// MaxWorkshopRunHistory caps persisted Script run rows retained per project.
	MaxWorkshopRunHistory = 100
	// MaxWorkshopHookSessions caps persisted Bench hook session rows retained per project.
	MaxWorkshopHookSessions = 50
	// MaxWorkshopRunLogs caps captured log entries per Script run.
	MaxWorkshopRunLogs = 500
	// MaxWorkshopHookSessionLogs caps captured log entries kept in a Bench hook session ring.
	MaxWorkshopHookSessionLogs = 500

	// MaxWorkshopSnippetNameRunes bounds a snippet's display name.
	MaxWorkshopSnippetNameRunes = 128
	// MaxWorkshopSnippetCodeBytes bounds a snippet's Lua source size (1 MiB).
	MaxWorkshopSnippetCodeBytes = 1 << 20
	// DefaultWorkshopRunTimeout is the default execution deadline for POST /workshop/run.
	DefaultWorkshopRunTimeout = 30 * time.Second
	// MaxWorkshopRunTimeout caps an explicit timeout_ms override on POST /workshop/run.
	MaxWorkshopRunTimeout = 5 * time.Minute
)

// WorkshopSnippetKind classifies a Bench snippet as a one-off script or a live hook.
type WorkshopSnippetKind string

const (
	WorkshopSnippetKindScript WorkshopSnippetKind = "script"
	WorkshopSnippetKindHook   WorkshopSnippetKind = "hook"
)

// Valid reports whether k is a known WorkshopSnippetKind.
func (k WorkshopSnippetKind) Valid() bool {
	return k == WorkshopSnippetKindScript || k == WorkshopSnippetKindHook
}

// WorkshopScope identifies whether a snippet or execution belongs to the open
// project or the machine-local Workshop library.
type WorkshopScope string

const (
	WorkshopScopeProject WorkshopScope = "project"
	WorkshopScopeLibrary WorkshopScope = "library"
)

// Valid reports whether s is a known WorkshopScope.
func (s WorkshopScope) Valid() bool {
	return s == WorkshopScopeProject || s == WorkshopScopeLibrary
}

// WorkshopRunStatus reports the terminal outcome of a Workshop script run.
type WorkshopRunStatus string

const (
	WorkshopRunStatusOK      WorkshopRunStatus = "ok"
	WorkshopRunStatusError   WorkshopRunStatus = "error"
	WorkshopRunStatusStopped WorkshopRunStatus = "stopped"
)

// Valid reports whether s is a known WorkshopRunStatus.
func (s WorkshopRunStatus) Valid() bool {
	return s == WorkshopRunStatusOK || s == WorkshopRunStatusError || s == WorkshopRunStatusStopped
}

// WorkshopHookStatus reports the open project's live Bench hook state.
type WorkshopHookStatus string

const (
	WorkshopHookStatusAttached         WorkshopHookStatus = "attached"
	WorkshopHookStatusDetached         WorkshopHookStatus = "detached"
	WorkshopHookStatusUntrustedPending WorkshopHookStatus = "untrusted_pending"
)

// WorkshopLogLevel classifies the severity of a Workshop run or Bench hook log entry.
type WorkshopLogLevel string

const (
	WorkshopLogLevelInfo  WorkshopLogLevel = "info"
	WorkshopLogLevelWarn  WorkshopLogLevel = "warn"
	WorkshopLogLevelError WorkshopLogLevel = "error"
)

// WorkshopLogSource identifies where a Workshop log entry originated.
type WorkshopLogSource string

const (
	WorkshopLogSourcePrint  WorkshopLogSource = "print"
	WorkshopLogSourceHook   WorkshopLogSource = "hook"
	WorkshopLogSourceScript WorkshopLogSource = "script"
)

var (
	// ErrWorkshopSnippetNotFound means a requested Workshop snippet does not exist.
	ErrWorkshopSnippetNotFound = errors.New("workshop snippet not found")
	// ErrInvalidWorkshopSnippet means a Workshop snippet name, kind, or code is invalid.
	ErrInvalidWorkshopSnippet = errors.New("invalid workshop snippet")
	// ErrWorkshopRunExists means a persisted Workshop run already uses the requested ID.
	ErrWorkshopRunExists = errors.New("workshop run id already exists")
)

// WorkshopSnippet is a saved Lua script or hook stored in either the open
// project or the machine-local Workshop library.
type WorkshopSnippet struct {
	ID         uuid.UUID           `json:"id"`
	Name       string              `json:"name"`
	Kind       WorkshopSnippetKind `json:"kind"`
	Code       string              `json:"code"`
	ActiveHook bool                `json:"-"`
	CreatedAt  time.Time           `json:"created_at"`
	UpdatedAt  time.Time           `json:"updated_at"`
}

// WorkshopLogEntry is one log or print line captured from a Workshop script run
// or Bench hook session.
type WorkshopLogEntry struct {
	Time   time.Time         `json:"time"`
	Level  WorkshopLogLevel  `json:"level"`
	Source WorkshopLogSource `json:"source,omitempty"`
	Text   string            `json:"text"`
}

// WorkshopRun records one persisted Bench script execution.
type WorkshopRun struct {
	ID           uuid.UUID          `json:"id"`
	SnippetID    *uuid.UUID         `json:"snippet_id,omitempty"`
	SnippetName  string             `json:"snippet_name"`
	Scope        WorkshopScope      `json:"scope"`
	CodeSnapshot string             `json:"code_snapshot"`
	Status       WorkshopRunStatus  `json:"status"`
	DurationMS   int64              `json:"duration_ms"`
	Result       any                `json:"result"`
	Error        string             `json:"error,omitempty"`
	Logs         []WorkshopLogEntry `json:"logs"`
	StartedAt    time.Time          `json:"started_at"`
}

// WorkshopHookSession records one persisted Bench hook attachment session.
type WorkshopHookSession struct {
	ID          uuid.UUID          `json:"id"`
	SnippetID   *uuid.UUID         `json:"snippet_id,omitempty"`
	SnippetName string             `json:"snippet_name"`
	Scope       WorkshopScope      `json:"scope"`
	AttachedAt  time.Time          `json:"attached_at"`
	DetachedAt  *time.Time         `json:"detached_at"`
	Hits        int64              `json:"hits"`
	Errors      int64              `json:"errors"`
	Logs        []WorkshopLogEntry `json:"logs"`
}

// WorkshopHookCodeDigest returns the canonical domain-separated SHA-256 hex
// digest for Bench hook source code.
func WorkshopHookCodeDigest(code string) string {
	sum := sha256.Sum256([]byte(WorkshopHookDigestDomain + code))
	return hex.EncodeToString(sum[:])
}

// ValidateWorkshopSnippet checks snippet name, kind, and code limits, returning
// the trimmed name on success.
func ValidateWorkshopSnippet(name string, kind WorkshopSnippetKind, code string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("%w: name must not be empty", ErrInvalidWorkshopSnippet)
	}
	if utf8.RuneCountInString(trimmed) > MaxWorkshopSnippetNameRunes {
		return "", fmt.Errorf("%w: name exceeds %d characters", ErrInvalidWorkshopSnippet, MaxWorkshopSnippetNameRunes)
	}
	if !kind.Valid() {
		return "", fmt.Errorf("%w: kind must be %q or %q", ErrInvalidWorkshopSnippet, WorkshopSnippetKindScript, WorkshopSnippetKindHook)
	}
	if len(code) > MaxWorkshopSnippetCodeBytes {
		return "", fmt.Errorf("%w: code exceeds %d bytes", ErrInvalidWorkshopSnippet, MaxWorkshopSnippetCodeBytes)
	}
	return trimmed, nil
}

// WorkshopRepository persists project-scoped Workshop Bench snippets, script
// run history, and hook session history in the project SQLite database.
type WorkshopRepository interface {
	ListWorkshopSnippets(ctx context.Context) ([]WorkshopSnippet, error)
	GetWorkshopSnippet(ctx context.Context, id uuid.UUID) (*WorkshopSnippet, error)
	CreateWorkshopSnippet(ctx context.Context, snippet *WorkshopSnippet) error
	UpdateWorkshopSnippet(ctx context.Context, snippet *WorkshopSnippet) error
	DeleteWorkshopSnippet(ctx context.Context, id uuid.UUID) error
	GetActiveWorkshopHookSnippet(ctx context.Context) (*WorkshopSnippet, error)
	SetActiveWorkshopHookSnippet(ctx context.Context, id *uuid.UUID) error

	InsertWorkshopRun(ctx context.Context, run *WorkshopRun, maxKeep int) error
	ListWorkshopRuns(ctx context.Context, limit int) ([]WorkshopRun, error)
	ClearWorkshopRuns(ctx context.Context) (int64, error)

	InsertWorkshopHookSession(ctx context.Context, session *WorkshopHookSession, maxKeep int) error
	UpdateWorkshopHookSession(ctx context.Context, session *WorkshopHookSession) error
	CloseOpenWorkshopHookSessions(ctx context.Context, detachedAt time.Time) error
	ListWorkshopHookSessions(ctx context.Context, limit int) ([]WorkshopHookSession, error)
	ClearWorkshopHookSessions(ctx context.Context) (int64, error)
}
