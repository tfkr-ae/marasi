package domain

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/cvss"
)

// MaxArtifactSize is the largest artifact payload accepted by the control API
// and Lua logbook API (20 MiB).
const MaxArtifactSize = 20 * 1024 * 1024

// ErrReportingAlreadyLinked means the request is already linked to the parent.
var ErrReportingAlreadyLinked = errors.New("request already linked")

// ErrReportingNotLinked means the requested parent/request link does not exist.
var ErrReportingNotLinked = errors.New("request is not linked")

// RetestStatus is the canonical outcome of a finding retest.
type RetestStatus string

const (
	RetestStatusFixed      RetestStatus = "Fixed"
	RetestStatusPartial    RetestStatus = "Partial"
	RetestStatusVulnerable RetestStatus = "Vulnerable"
)

// CanonicalRetestStatus normalizes a retest status string to its canonical
// casing. Empty and unknown values report false.
func CanonicalRetestStatus(status string) (RetestStatus, bool) {
	switch {
	case strings.EqualFold(status, string(RetestStatusFixed)):
		return RetestStatusFixed, true
	case strings.EqualFold(status, string(RetestStatusPartial)):
		return RetestStatusPartial, true
	case strings.EqualFold(status, string(RetestStatusVulnerable)):
		return RetestStatusVulnerable, true
	default:
		return "", false
	}
}

// CanonicalFindingSeverity normalizes a finding severity string to its
// canonical casing (or "" when unset). It reports false for unknown values.
func CanonicalFindingSeverity(severity string) (string, bool) {
	switch {
	case severity == "":
		return "", true
	case strings.EqualFold(severity, "Critical"):
		return "Critical", true
	case strings.EqualFold(severity, "High"):
		return "High", true
	case strings.EqualFold(severity, "Medium"):
		return "Medium", true
	case strings.EqualFold(severity, "Low"):
		return "Low", true
	case strings.EqualFold(severity, "Informational"):
		return "Informational", true
	default:
		return "", false
	}
}

// FindingCVSSValidationError describes a CVSS vector or score that a finding
// cannot store. Code is "invalid_cvss_vector" or "invalid_cvss_score".
type FindingCVSSValidationError struct {
	Code    string
	Message string
	Err     error
}

func (e *FindingCVSSValidationError) Error() string { return e.Message }

func (e *FindingCVSSValidationError) Unwrap() error { return e.Err }

// NormalizeFindingCVSS validates and normalizes the CVSS 3.1 base vector and
// score a finding mutation leaves the finding with, setting both fields on
// mutation whenever either is sent so the pair is written together.
func NormalizeFindingCVSS(mutation *FindingMutation, current *Finding) *FindingCVSSValidationError {
	if mutation.CVSSVector == nil && mutation.CVSSScore == nil {
		return nil
	}
	vector := current.CVSSVector
	if mutation.CVSSVector != nil {
		vector = *mutation.CVSSVector
	}
	var normalized string
	var score float64
	if strings.TrimSpace(vector) != "" {
		var err error
		normalized, score, err = cvss.Base(vector)
		if err != nil {
			if mutation.CVSSVector == nil {
				return &FindingCVSSValidationError{
					Code:    "invalid_cvss_vector",
					Message: fmt.Sprintf("the stored cvss_vector %q is not a CVSS 3.1 base vector (%v); send cvss_vector with cvss_score", vector, err),
					Err:     err,
				}
			}
			return &FindingCVSSValidationError{
				Code:    "invalid_cvss_vector",
				Message: fmt.Sprintf("cvss_vector %q is not a CVSS 3.1 base vector: %v", vector, err),
				Err:     err,
			}
		}
	}
	// Scores have one decimal place; compare in tenths so 4.3 sent as JSON
	// matches 4.3 worked out.
	if sent := mutation.CVSSScore; sent != nil && math.Round(*sent*10) != math.Round(score*10) {
		if normalized == "" {
			return &FindingCVSSValidationError{
				Code:    "invalid_cvss_score",
				Message: fmt.Sprintf("cvss_score %g needs a cvss_vector; an unscored finding has cvss_score 0", *sent),
			}
		}
		return &FindingCVSSValidationError{
			Code:    "invalid_cvss_score",
			Message: fmt.Sprintf("cvss_score %g does not match %g, the score of %s; omit cvss_score to have it worked out", *sent, score, normalized),
		}
	}
	mutation.CVSSVector, mutation.CVSSScore = &normalized, &score
	return nil
}

// FindingMutation changes only supplied metadata fields; traffic links are separate.
// TestCaseIDSet distinguishes omission from clearing the optional association.
type FindingMutation struct {
	Title         *string
	Severity      *string
	CVSSVector    *string
	CVSSScore     *float64
	WriteUp       *string
	TreatmentPlan *string
	TestCaseID    *uuid.UUID
	TestCaseIDSet bool
}

// TestCaseMutation changes only supplied metadata fields; traffic links are separate.
type TestCaseMutation struct {
	Title       *string
	Description *string
	Category    *string
	Tags        *[]string
	Note        *string
}

// RetestMutation changes only supplied metadata fields of a finding retest;
// traffic links are separate.
type RetestMutation struct {
	Status   *RetestStatus
	Note     *string
	TestedAt *time.Time
}

// Retest represents a chronological remediation verification check recorded
// against a finding.
type Retest struct {
	// ID is the unique identifier for the retest.
	ID uuid.UUID
	// FindingID is the finding this retest verifies.
	FindingID uuid.UUID
	// Status is the canonical outcome (Fixed, Partial, or Vulnerable).
	Status RetestStatus
	// Note records Markdown observations for this retest.
	Note string
	// Requests is the list of associated HTTP request IDs linked to this retest.
	Requests []uuid.UUID
	// TestedAt is when this retest was performed.
	TestedAt time.Time
	// CreatedAt is when this retest was recorded.
	CreatedAt time.Time
}

// TestCase represents a single security test case with its metadata and associated data.
type TestCase struct {
	// ID is the unique identifier for the test case.
	ID uuid.UUID
	// Title is the short name of the test case.
	Title string
	// Description provides detailed information about what the test case covers.
	Description string
	// Category is the classification group for the test case.
	Category string
	// Tags are labels used for filtering and organizing test cases.
	Tags []string
	// Requests is a list of associated HTTP request IDs.
	Requests []uuid.UUID
	// Artifacts is a list of metadata for files associated with this test case.
	Artifacts []*ArtifactMetadata
	// Note contains additional researcher observations.
	Note string
	// CreatedAt is the timestamp when the test case was first recorded.
	CreatedAt time.Time
}

// Finding represents a security vulnerability or discovery identified during testing.
type Finding struct {
	// ID is the unique identifier for the finding.
	ID uuid.UUID
	// TestCaseID is an optional reference to the test case that triggered this finding.
	TestCaseID *uuid.UUID
	// Title is the short name of the finding.
	Title string
	// Requests is a list of associated HTTP request IDs that demonstrate the finding.
	Requests []uuid.UUID
	// CVSSVector is the CVSS v3.1 vector string.
	CVSSVector string
	// CVSSScore is the numerical CVSS score.
	CVSSScore float64
	// Severity is the qualitative rating (e.g., Low, Medium, High, Critical).
	Severity string
	// WriteUp is the detailed explanation of the finding, impact, and reproduction steps.
	WriteUp string
	// TreatmentPlan provides recommendations for remediation.
	TreatmentPlan string
	// Artifacts is a list of metadata for files associated with this finding.
	Artifacts []*ArtifactMetadata
	// Retests is the chronological list of remediation checks recorded for this finding.
	Retests []*Retest
	// CreatedAt is the timestamp when the finding was first recorded.
	CreatedAt time.Time
}

// ArtifactMetadata contains the properties of an associated file without its raw data.
type ArtifactMetadata struct {
	// ID is the unique identifier for the artifact.
	ID uuid.UUID
	// Filename is the original name of the file.
	Filename string
	// MimeType is the media type of the file content.
	MimeType string
	// Size is the size of the file in bytes.
	Size int64
	// CreatedAt is the timestamp when the artifact was uploaded.
	CreatedAt time.Time
}

// Artifact represents a file associated with a test case or finding, including its raw data.
type Artifact struct {
	// ArtifactMetadata embeds the file's properties.
	*ArtifactMetadata
	// TestCaseID is an optional reference to an associated test case.
	TestCaseID *uuid.UUID
	// FindingID is an optional reference to an associated finding.
	FindingID *uuid.UUID
	// Data is the raw byte content of the file.
	Data []byte
}

// ReportMetadata contains high level properties for the report.
type ReportMetadata struct {
	Title            string         `json:"title"`
	Client           string         `json:"client"`
	Type             string         `json:"type"`
	IsDraft          bool           `json:"is_draft"`
	Scope            string         `json:"scope"`
	Assessor         string         `json:"assessor"`
	Start            time.Time      `json:"start"`
	End              time.Time      `json:"end"`
	CreatedAt        time.Time      `json:"created_at"`
	TruncateLength   int            `json:"truncate_length"`
	CustomProperties map[string]any `json:"custom_properties"`
}

// ReportPayload is the data injected into the user template.
type ReportPayload struct {
	Metadata  ReportMetadata `json:"metadata"`
	TestCases []*TestCase    `json:"test_cases"`
	Findings  []*Finding     `json:"findings"`
}

// ReportGenerator defines the interface for managing report templates and executing reports.
type ReportGenerator interface {
	// ListTemplates returns the saved report templates available to the generator.
	ListTemplates() ([]string, error)
	// LoadTemplate retrieves a saved report template by name.
	LoadTemplate(name string) ([]byte, error)
	// SaveTemplate stores a reusable report template by name.
	SaveTemplate(name string, data []byte) error
	// Execute renders a report from raw template bytes and a report payload.
	Execute(rawTemplate []byte, payload *ReportPayload) ([]byte, error)
	// Validate parses rawTemplate and executes it with an empty payload.
	Validate(rawTemplate []byte) error
}

// ReportingRepository defines the interface for persisting and retrieving reporting data.
type ReportingRepository interface {
	// GetTestCase retrieves a single test case by its ID.
	GetTestCase(uuid.UUID) (*TestCase, error)
	// SaveTestCase persists a test case, performing an upsert if it already exists.
	SaveTestCase(*TestCase) error
	// UpdateTestCase changes supplied fields of an existing test case, never inserting it.
	UpdateTestCase(uuid.UUID, TestCaseMutation) error
	// ListTestCases returns all recorded test cases ordered by creation date.
	ListTestCases() ([]*TestCase, error)
	// DeleteTestCase removes a test case by its ID.
	DeleteTestCase(uuid.UUID) error
	// LinkRequestToTestCase associates an HTTP request with a test case.
	LinkRequestToTestCase(uuid.UUID, uuid.UUID) error
	// UnlinkRequestFromTestCase removes the association between a request and a test case.
	UnlinkRequestFromTestCase(uuid.UUID, uuid.UUID) error
	// GetTestCaseRequests retrieves oldest-first traffic summaries linked to a test case.
	GetTestCaseRequests(uuid.UUID) ([]*RequestResponseSummary, error)
	// ListTestCaseRequests retrieves the traffic summaries linked to every test case,
	// keyed by test case id, oldest-first within each.
	ListTestCaseRequests() (map[uuid.UUID][]*RequestResponseSummary, error)
	// ListTestCaseRequestIDs retrieves the request IDs linked to every test case,
	// keyed by test case id, oldest-first within each.
	ListTestCaseRequestIDs() (map[uuid.UUID][]uuid.UUID, error)

	// GetFinding retrieves a single finding by its ID.
	GetFinding(uuid.UUID) (*Finding, error)
	// SaveFinding persists a finding, performing an upsert if it already exists.
	SaveFinding(*Finding) error
	// UpdateFinding changes supplied fields of an existing finding, never inserting it.
	UpdateFinding(uuid.UUID, FindingMutation) error
	// ListFindings returns all recorded findings ordered by creation date.
	ListFindings() ([]*Finding, error)
	// DeleteFinding removes a finding by its ID.
	DeleteFinding(uuid.UUID) error
	// LinkRequestToFinding associates an HTTP request with a finding.
	LinkRequestToFinding(uuid.UUID, uuid.UUID) error
	// UnlinkRequestFromFinding removes the association between a request and a finding.
	UnlinkRequestFromFinding(uuid.UUID, uuid.UUID) error
	// GetFindingRequests retrieves oldest-first traffic summaries linked to a finding.
	GetFindingRequests(uuid.UUID) ([]*RequestResponseSummary, error)
	// ListFindingRequests retrieves the traffic summaries linked to every finding,
	// keyed by finding id, oldest-first within each.
	ListFindingRequests() (map[uuid.UUID][]*RequestResponseSummary, error)
	// ListFindingRequestIDs retrieves the request IDs linked to every finding,
	// keyed by finding id, oldest-first within each.
	ListFindingRequestIDs() (map[uuid.UUID][]uuid.UUID, error)

	// GetFindingRetest retrieves a single retest belonging to findingID.
	GetFindingRetest(findingID, retestID uuid.UUID) (*Retest, error)
	// ListFindingRetests retrieves all retests of a finding ordered by (tested_at ASC, id ASC).
	ListFindingRetests(findingID uuid.UUID) ([]*Retest, error)
	// SaveFindingRetest persists a retest and its initial request links atomically.
	SaveFindingRetest(*Retest) error
	// UpdateFindingRetest changes supplied fields of an existing retest, never inserting it.
	UpdateFindingRetest(findingID, retestID uuid.UUID, mutation RetestMutation) error
	// DeleteFindingRetest removes a retest belonging to findingID.
	DeleteFindingRetest(findingID, retestID uuid.UUID) error
	// LinkRequestToFindingRetest associates an HTTP request with a finding retest.
	LinkRequestToFindingRetest(findingID, retestID, requestID uuid.UUID) error
	// UnlinkRequestFromFindingRetest removes the association between a request and a finding retest.
	UnlinkRequestFromFindingRetest(findingID, retestID, requestID uuid.UUID) error
	// GetFindingRetestRequests retrieves oldest-first traffic summaries linked to a retest.
	GetFindingRetestRequests(retestID uuid.UUID) ([]*RequestResponseSummary, error)
	// ListFindingRetestRequestsByFinding retrieves oldest-first traffic summaries linked to
	// every retest of findingID, keyed by retest id.
	ListFindingRetestRequestsByFinding(findingID uuid.UUID) (map[uuid.UUID][]*RequestResponseSummary, error)
	// ListFindingRetestRequests retrieves oldest-first traffic summaries linked to every
	// finding retest, keyed by retest id.
	ListFindingRetestRequests() (map[uuid.UUID][]*RequestResponseSummary, error)

	// SaveArtifact persists an artifact and its raw data.
	SaveArtifact(*Artifact) error
	// GetArtifact retrieves an artifact, including its raw data, by its ID.
	GetArtifact(uuid.UUID) (*Artifact, error)
	// ListArtifacts returns artifact metadata and parent IDs newest-first, without raw data.
	ListArtifacts() ([]*Artifact, error)
	// DeleteArtifact removes an artifact by its ID.
	DeleteArtifact(uuid.UUID) error
}
