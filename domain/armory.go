package domain

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/stream"
)

// ErrArmoryTemplateNotFound means no Armory template has the requested ID.
var ErrArmoryTemplateNotFound = errors.New("armory template not found")

// ErrArmoryRunNotFound means no Armory run has the requested ID.
var ErrArmoryRunNotFound = errors.New("armory run not found")

// ArmoryAttackType identifies how payloads are applied to a template.
type ArmoryAttackType string

const (
	// ArmoryAttackHarpoon applies one payload set to each template input in turn.
	ArmoryAttackHarpoon ArmoryAttackType = "harpoon"
	// ArmoryAttackBroadside applies the same payload to every template input.
	ArmoryAttackBroadside ArmoryAttackType = "broadside"
	// ArmoryAttackTandem advances multiple payload sets together.
	ArmoryAttackTandem ArmoryAttackType = "tandem"
	// ArmoryAttackMaelstrom generates every combination of its payload sets.
	ArmoryAttackMaelstrom ArmoryAttackType = "maelstrom"
)

// ParseArmoryAttackType returns the canonical attack type for value, ignoring case.
func ParseArmoryAttackType(value string) (ArmoryAttackType, bool) {
	for _, attackType := range []ArmoryAttackType{
		ArmoryAttackHarpoon,
		ArmoryAttackBroadside,
		ArmoryAttackTandem,
		ArmoryAttackMaelstrom,
	} {
		if strings.EqualFold(string(attackType), value) {
			return attackType, true
		}
	}
	return "", false
}

// ArmoryRunStatus identifies the lifecycle state of an Armory run.
type ArmoryRunStatus string

const (
	// ArmoryRunDraft indicates that a run has been created but not started.
	ArmoryRunDraft ArmoryRunStatus = "draft"
	// ArmoryRunInProgress indicates that a run is executing.
	ArmoryRunInProgress ArmoryRunStatus = "in_progress"
	// ArmoryRunPaused indicates that a tester paused a run in progress. It
	// sends nothing until it is resumed, and lives only in the instance
	// running it.
	ArmoryRunPaused ArmoryRunStatus = "paused"
	// ArmoryRunCompleted indicates that a run finished successfully.
	ArmoryRunCompleted ArmoryRunStatus = "complete"
	// ArmoryRunFailed indicates that a run stopped because of an error.
	ArmoryRunFailed ArmoryRunStatus = "failed"
	// ArmoryRunCancelled indicates that a user stopped a run, or that the
	// instance running it stopped mid-run.
	ArmoryRunCancelled ArmoryRunStatus = "cancelled"
)

// ArmoryRunActiveStatuses lists the statuses of a run that has started and
// not finished: in progress or paused.
var ArmoryRunActiveStatuses = []ArmoryRunStatus{ArmoryRunInProgress, ArmoryRunPaused}

// Active reports whether status is one of ArmoryRunActiveStatuses.
func (status ArmoryRunStatus) Active() bool {
	return slices.Contains(ArmoryRunActiveStatuses, status)
}

// ArmoryTemplate is a reusable raw HTTP request template.
type ArmoryTemplate struct {
	// ID uniquely identifies the template.
	ID uuid.UUID
	// Name is the display name of the template.
	Name string
	// Description explains the purpose of the template.
	Description string
	// RawTemplate contains the Go template used to generate requests.
	RawTemplate string
	// Framing is the template's request message framing: empty, or grpc,
	// grpc-web or connect for a template with a message-form body (GLOSSARY).
	Framing stream.Framing
}

// ArmoryRun is an execution of an Armory template with a fixed configuration.
type ArmoryRun struct {
	// ID uniquely identifies the run.
	ID uuid.UUID
	// TemplateID identifies the source template.
	TemplateID uuid.UUID
	// TemplateSnapshot preserves the raw template used by this run.
	TemplateSnapshot string
	// TemplateFraming preserves the template's request framing, empty for
	// a template with no message-form body.
	TemplateFraming stream.Framing
	// UseHTTPS controls whether generated requests use HTTPS.
	UseHTTPS bool
	// Wordlists contains the ordered names of the wordlists used by the run.
	Wordlists []string
	// Status is the current lifecycle state of the run.
	Status ArmoryRunStatus
	// AttackType determines how payloads are applied to template inputs.
	AttackType ArmoryAttackType
	// MaxConcurrent limits the number of requests executing at once.
	MaxConcurrent int

	// CreatedAt is when the run was created.
	CreatedAt time.Time
	// StartedAt is when execution began, or nil if the run has not started.
	StartedAt *time.Time
	// FinishedAt is when execution ended, or nil if the run has not finished.
	FinishedAt *time.Time

	// Progress counts what the run has done so far. It is read with the
	// run and never written with it.
	Progress ArmoryRunProgress
}

// ArmoryRunProgress counts the requests a run has made so far.
type ArmoryRunProgress struct {
	// Entries is the number of requests the run sent and stored as pairs.
	Entries int
	// FailedAttempts is the number of requests the run built but did not
	// send, because a message did not encode.
	FailedAttempts int
}

// ArmoryPayload is the value a request put at one template position.
type ArmoryPayload struct {
	// Position is the zero-based template position.
	Position int
	// Value is the payload placed there.
	Value string
}

// ArmoryFailedAttempt is a request a run built but did not send, because a
// payload left one of its messages unable to encode (GLOSSARY: Failed
// attempt). It is not a pair: nothing went on the wire.
type ArmoryFailedAttempt struct {
	// ID uniquely identifies the failed attempt, in the order it was made.
	ID uuid.UUID
	// RunID identifies the Armory run.
	RunID uuid.UUID
	// Payloads are the request's payloads, ordered by position.
	Payloads []ArmoryPayload
	// Error says why the request could not be built.
	Error string
	// CreatedAt is when the attempt was made.
	CreatedAt time.Time
}

// ArmoryEntry associates a generated proxy request with an Armory run.
type ArmoryEntry struct {
	// RunID identifies the Armory run.
	RunID uuid.UUID
	// RequestID identifies the generated proxy request.
	RequestID uuid.UUID
}

// ArmoryRepository defines persistence operations for templates, runs, and request links.
type ArmoryRepository interface {
	// GetArmoryTemplates returns all Armory templates.
	GetArmoryTemplates() ([]*ArmoryTemplate, error)
	// GetArmoryTemplate returns an Armory template by ID.
	GetArmoryTemplate(id uuid.UUID) (*ArmoryTemplate, error)
	// CreateArmoryTemplate persists an Armory template.
	CreateArmoryTemplate(template *ArmoryTemplate) error
	// UpdateArmoryTemplate updates an existing Armory template.
	UpdateArmoryTemplate(template *ArmoryTemplate) error
	// DeleteArmoryTemplate deletes an Armory template by ID.
	DeleteArmoryTemplate(id uuid.UUID) error

	// GetArmoryRun returns an Armory run by ID.
	GetArmoryRun(id uuid.UUID) (*ArmoryRun, error)
	// GetArmoryRuns returns all runs created from a template.
	GetArmoryRuns(templateID uuid.UUID) ([]*ArmoryRun, error)
	// CreateArmoryRun persists an Armory run.
	CreateArmoryRun(run *ArmoryRun) error
	// UpdateArmoryRun updates the lifecycle state and timestamps of a run.
	UpdateArmoryRun(run *ArmoryRun) error
	// DeleteArmoryRun deletes an Armory run by ID.
	DeleteArmoryRun(id uuid.UUID) error
	// CancelInterruptedArmoryRuns marks every in-progress or paused run cancelled and
	// finished now. Call it only while no run executes in this project.
	CancelInterruptedArmoryRuns() error

	// GetArmoryEntries returns all request links for a run.
	GetArmoryEntries(runID uuid.UUID) ([]*ArmoryEntry, error)
	// ListArmoryRunTraffic returns an oldest-first page of traffic linked to a
	// run, and whether every pair is in the traffic index.
	ListArmoryRunTraffic(runID uuid.UUID, cursor *uuid.UUID, limit int) (items []*RequestResponseSummary, nextCursor *uuid.UUID, indexComplete bool, err error)
	// CreateArmoryEntry links a generated request to a run.
	CreateArmoryEntry(entry *ArmoryEntry) error

	// CreateArmoryFailedAttempt records a request a run did not send.
	CreateArmoryFailedAttempt(attempt *ArmoryFailedAttempt) error
	// GetArmoryFailedAttempts returns a run's failed attempts, oldest first.
	GetArmoryFailedAttempts(runID uuid.UUID) ([]*ArmoryFailedAttempt, error)
}
