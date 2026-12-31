package db

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.ReportingRepository = (*Repository)(nil)

// dbTestCase represents the database schema for a test case.
type dbTestCase struct {
	ID          uuid.UUID   `db:"id"`
	Title       string      `db:"title"`
	Description string      `db:"description"`
	Category    string      `db:"category"`
	Tags        StringArray `db:"tags"`
	Note        string      `db:"note"`
	CreatedAt   time.Time   `db:"created_at"`
}

// toDomainTestCase converts a database test case model to a domain test case model.
func toDomainTestCase(dbTC *dbTestCase, requests []uuid.UUID, artifacts []*domain.ArtifactMetadata) *domain.TestCase {
	tags := []string(dbTC.Tags)
	if tags == nil {
		tags = make([]string, 0)
	}

	if requests == nil {
		requests = make([]uuid.UUID, 0)
	}

	if artifacts == nil {
		artifacts = make([]*domain.ArtifactMetadata, 0)
	}
	return &domain.TestCase{
		ID:          dbTC.ID,
		Title:       dbTC.Title,
		Description: dbTC.Description,
		Category:    dbTC.Category,
		Tags:        tags,
		Requests:    requests,
		Artifacts:   artifacts,
		Note:        dbTC.Note,
		CreatedAt:   dbTC.CreatedAt,
	}
}

// fromDomainTestCase converts a domain test case model to a database test case model.
func fromDomainTestCase(domainTC *domain.TestCase) *dbTestCase {
	return &dbTestCase{
		ID:          domainTC.ID,
		Title:       domainTC.Title,
		Description: domainTC.Description,
		Category:    domainTC.Category,
		Tags:        StringArray(domainTC.Tags),
		Note:        domainTC.Note,
	}
}

// GetTestCase retrieves a test case from the database by ID, including its associated requests and artifacts.
func (repo *Repository) GetTestCase(id uuid.UUID) (*domain.TestCase, error) {
	var dbTC dbTestCase
	requestIDs := make([]uuid.UUID, 0)
	dbArtifacts := make([]dbArtifactMetadata, 0)

	queryTC := `
		SELECT id, title, description, category, tags, note, created_at 
		FROM test_cases 
		WHERE id = ?
	`
	queryRequests := `
		SELECT request_id 
		FROM test_case_requests 
		WHERE test_case_id = ?
	`
	queryArtifacts := `
		SELECT id, filename, mime_type, size_bytes, created_at 
		FROM artifacts 
		WHERE test_case_id = ?
		ORDER BY created_at ASC, id ASC
	`

	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		if err := tx.Get(&dbTC, queryTC, id); err != nil {
			return fmt.Errorf("getting test case %s: %w", id, err)
		}
		if err := tx.Select(&requestIDs, queryRequests, id); err != nil {
			return fmt.Errorf("getting requests for test case %s: %w", id, err)
		}
		if err := tx.Select(&dbArtifacts, queryArtifacts, id); err != nil {
			return fmt.Errorf("getting artifacts for test case %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	domainArtifacts := make([]*domain.ArtifactMetadata, len(dbArtifacts))
	for i, dbA := range dbArtifacts {
		domainArtifacts[i] = toDomainArtifactMetadata(&dbA)
	}

	return toDomainTestCase(&dbTC, requestIDs, domainArtifacts), nil
}

// SaveTestCase upserts a test case and updates its request links in a transaction.
func (repo *Repository) SaveTestCase(domainTC *domain.TestCase) error {
	dbTestCase := fromDomainTestCase(domainTC)

	tx, err := repo.writer.Beginx()
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	upsertTestCase := `
		INSERT INTO test_cases (id, title, description, category, tags, note, created_at)
			VALUES (:id, :title, :description, :category, :tags, :note, CURRENT_TIMESTAMP)
			ON CONFLICT(id) DO UPDATE SET
				title = excluded.title,
				description = excluded.description,
				category = excluded.category,
				tags = excluded.tags,
				note = excluded.note
	`

	_, err = tx.NamedExec(upsertTestCase, dbTestCase)
	if err != nil {
		return fmt.Errorf("inserting test case %s: %w", dbTestCase.Title, err)
	}

	_, err = tx.Exec(`DELETE FROM test_case_requests WHERE test_case_id = ?`, dbTestCase.ID)
	if err != nil {
		return fmt.Errorf("deleting test case requests for test case %s: %w", dbTestCase.ID, err)
	}

	if len(domainTC.Requests) > 0 {
		insertTestCaseRequests := `INSERT INTO test_case_requests (test_case_id, request_id) VALUES (?, ?)`

		stmt, err := tx.Preparex(insertTestCaseRequests)
		if err != nil {
			return fmt.Errorf("preparing query test case request query: %w", err)
		}
		defer stmt.Close()

		for _, reqID := range domainTC.Requests {
			_, err := stmt.Exec(dbTestCase.ID, reqID)
			if err != nil {
				return fmt.Errorf("linking test case to request %s: %w", reqID, err)
			}
		}
	}

	return tx.Commit()
}

// UpdateTestCase atomically changes only supplied metadata, leaving links untouched.
func (repo *Repository) UpdateTestCase(id uuid.UUID, mutation domain.TestCaseMutation) error {
	columns := []string{}
	args := []any{}
	set := func(column string, value any) {
		columns = append(columns, column+" = ?")
		args = append(args, value)
	}
	if mutation.Title != nil {
		set("title", *mutation.Title)
	}
	if mutation.Description != nil {
		set("description", *mutation.Description)
	}
	if mutation.Category != nil {
		set("category", *mutation.Category)
	}
	if mutation.Tags != nil {
		set("tags", StringArray(*mutation.Tags))
	}
	if mutation.Note != nil {
		set("note", *mutation.Note)
	}
	if len(columns) == 0 {
		columns = append(columns, "id = id")
	}
	args = append(args, id)
	result, err := repo.writer.Exec("UPDATE test_cases SET "+strings.Join(columns, ", ")+" WHERE id = ?", args...)
	if err != nil {
		return fmt.Errorf("updating test case %s: %w", id, err)
	}
	return changedRow(result, sql.ErrNoRows)
}

// ListTestCases retrieves all test cases with their associated requests and artifacts.
func (repo *Repository) ListTestCases() ([]*domain.TestCase, error) {
	type tcRequestRow struct {
		TestCaseID uuid.UUID `db:"test_case_id"`
		RequestID  uuid.UUID `db:"request_id"`
	}

	type listArtifactRow struct {
		TestCaseID uuid.UUID `db:"test_case_id"`
		dbArtifactMetadata
	}

	var dbTCs []dbTestCase
	var junctionRows []tcRequestRow
	var artifactRows []listArtifactRow

	queryTCs := `
		SELECT id, title, description, category, tags, note, created_at 
		FROM test_cases 
		ORDER BY created_at DESC
	`
	queryRequests := `
		SELECT test_case_id, request_id 
		FROM test_case_requests
	`
	queryArtifacts := `
		SELECT id, test_case_id, filename, mime_type, size_bytes, created_at 
		FROM artifacts
		WHERE test_case_id IS NOT NULL
		ORDER BY created_at ASC, id ASC
	`

	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		if err := tx.Select(&dbTCs, queryTCs); err != nil {
			return fmt.Errorf("listing test cases: %w", err)
		}
		if len(dbTCs) == 0 {
			return nil
		}
		if err := tx.Select(&junctionRows, queryRequests); err != nil {
			return fmt.Errorf("listing test case requests: %w", err)
		}
		if err := tx.Select(&artifactRows, queryArtifacts); err != nil {
			return fmt.Errorf("listing artifacts: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if len(dbTCs) == 0 {
		return make([]*domain.TestCase, 0), nil
	}

	requestsMap := make(map[uuid.UUID][]uuid.UUID)
	for _, row := range junctionRows {
		requestsMap[row.TestCaseID] = append(requestsMap[row.TestCaseID], row.RequestID)
	}

	artifactsMap := make(map[uuid.UUID][]*domain.ArtifactMetadata)
	for _, row := range artifactRows {
		domainMetaPtr := toDomainArtifactMetadata(&row.dbArtifactMetadata)
		artifactsMap[row.TestCaseID] = append(artifactsMap[row.TestCaseID], domainMetaPtr)
	}

	result := make([]*domain.TestCase, len(dbTCs))
	for i, dbTC := range dbTCs {
		reqs := requestsMap[dbTC.ID]
		arts := artifactsMap[dbTC.ID]

		result[i] = toDomainTestCase(&dbTC, reqs, arts)
	}

	return result, nil
}

// DeleteTestCase removes a test case from the database.
func (repo *Repository) DeleteTestCase(id uuid.UUID) error {
	query := `DELETE FROM test_cases WHERE id = ?`

	_, err := repo.writer.Exec(query, id)
	if err != nil {
		return fmt.Errorf("deleting test case %s: %w", id, err)
	}

	return nil
}

// dbFinding represents the database schema for a finding.
type dbFinding struct {
	ID            uuid.UUID  `db:"id"`
	TestCaseID    *uuid.UUID `db:"test_case_id"`
	Title         string     `db:"title"`
	CVSSVector    string     `db:"cvss_vector"`
	CVSSScore     float64    `db:"cvss_score"`
	Severity      string     `db:"severity"`
	WriteUp       string     `db:"writeup"`
	TreatmentPlan string     `db:"treatment_plan"`
	CreatedAt     time.Time  `db:"created_at"`
}

// toDomainFinding converts a database finding model to a domain finding model.
func toDomainFinding(dbF *dbFinding, requests []uuid.UUID, artifacts []*domain.ArtifactMetadata, retests []*domain.Retest) *domain.Finding {
	if requests == nil {
		requests = make([]uuid.UUID, 0)
	}

	if artifacts == nil {
		artifacts = make([]*domain.ArtifactMetadata, 0)
	}

	if retests == nil {
		retests = make([]*domain.Retest, 0)
	}
	return &domain.Finding{
		ID:            dbF.ID,
		TestCaseID:    dbF.TestCaseID,
		Title:         dbF.Title,
		Requests:      requests,
		CVSSVector:    dbF.CVSSVector,
		CVSSScore:     dbF.CVSSScore,
		Severity:      dbF.Severity,
		WriteUp:       dbF.WriteUp,
		TreatmentPlan: dbF.TreatmentPlan,
		Artifacts:     artifacts,
		Retests:       retests,
		CreatedAt:     dbF.CreatedAt,
	}
}

// fromDomainFinding converts a domain finding model to a database finding model.
func fromDomainFinding(domainFinding *domain.Finding) *dbFinding {
	return &dbFinding{
		ID:            domainFinding.ID,
		TestCaseID:    domainFinding.TestCaseID,
		Title:         domainFinding.Title,
		CVSSVector:    domainFinding.CVSSVector,
		CVSSScore:     domainFinding.CVSSScore,
		Severity:      domainFinding.Severity,
		WriteUp:       domainFinding.WriteUp,
		TreatmentPlan: domainFinding.TreatmentPlan,
		CreatedAt:     domainFinding.CreatedAt,
	}
}

// GetFinding retrieves a finding from the database by ID, including its associated requests, artifacts, and retests.
func (repo *Repository) GetFinding(id uuid.UUID) (*domain.Finding, error) {
	type retestRequestRow struct {
		RetestID  uuid.UUID `db:"retest_id"`
		RequestID uuid.UUID `db:"request_id"`
	}

	var dbF dbFinding
	requestIDs := make([]uuid.UUID, 0)
	dbArtifacts := make([]dbArtifactMetadata, 0)
	dbRetests := make([]dbFindingRetest, 0)
	retestReqRows := make([]retestRequestRow, 0)

	queryF := `
		SELECT id, test_case_id, title, cvss_vector, cvss_score, severity, writeup, treatment_plan, created_at 
		FROM findings
		WHERE id = ?
	`
	queryRequests := `
		SELECT request_id 
		FROM finding_requests 
		WHERE finding_id = ?
	`
	queryArtifacts := `
		SELECT id, filename, mime_type, size_bytes, created_at 
		FROM artifacts 
		WHERE finding_id = ?
		ORDER BY created_at ASC, id ASC
	`
	queryRetests := `
		SELECT id, finding_id, status, note, tested_at, created_at
		FROM finding_retests
		WHERE finding_id = ?
		ORDER BY tested_at ASC, id ASC
	`
	queryRetestRequests := `
		SELECT frr.retest_id, frr.request_id
		FROM finding_retest_requests frr
		JOIN finding_retests fr ON fr.id = frr.retest_id
		JOIN request r ON r.id = frr.request_id
		WHERE fr.finding_id = ?
		ORDER BY frr.retest_id, r.requested_at ASC, r.id ASC
	`

	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		if err := tx.Get(&dbF, queryF, id); err != nil {
			return fmt.Errorf("getting finding %s: %w", id, err)
		}
		if err := tx.Select(&requestIDs, queryRequests, id); err != nil {
			return fmt.Errorf("getting requests for finding %s: %w", id, err)
		}
		if err := tx.Select(&dbArtifacts, queryArtifacts, id); err != nil {
			return fmt.Errorf("getting artifacts for finding %s: %w", id, err)
		}
		if err := tx.Select(&dbRetests, queryRetests, id); err != nil {
			return fmt.Errorf("getting retests for finding %s: %w", id, err)
		}
		if len(dbRetests) > 0 {
			if err := tx.Select(&retestReqRows, queryRetestRequests, id); err != nil {
				return fmt.Errorf("getting retest requests for finding %s: %w", id, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	domainArtifacts := make([]*domain.ArtifactMetadata, len(dbArtifacts))
	for i, dbA := range dbArtifacts {
		domainArtifacts[i] = toDomainArtifactMetadata(&dbA)
	}

	retestRequestsMap := make(map[uuid.UUID][]uuid.UUID)
	for _, row := range retestReqRows {
		retestRequestsMap[row.RetestID] = append(retestRequestsMap[row.RetestID], row.RequestID)
	}
	domainRetests := make([]*domain.Retest, len(dbRetests))
	for i := range dbRetests {
		domainRetests[i] = toDomainFindingRetest(&dbRetests[i], retestRequestsMap[dbRetests[i].ID])
	}

	return toDomainFinding(&dbF, requestIDs, domainArtifacts, domainRetests), nil
}

// SaveFinding upserts a finding and updates its request links in a transaction.
func (repo *Repository) SaveFinding(domainF *domain.Finding) error {
	dbFinding := fromDomainFinding(domainF)

	tx, err := repo.writer.Beginx()
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	upsertFinding := `
    INSERT INTO findings (
        id, test_case_id, title, cvss_vector, cvss_score, 
        severity, writeup, treatment_plan, created_at
    )
    VALUES (
        :id, :test_case_id, :title, :cvss_vector, :cvss_score, 
        :severity, :writeup, :treatment_plan, CURRENT_TIMESTAMP
    )
    ON CONFLICT(id) DO UPDATE SET
        test_case_id = excluded.test_case_id,
        title = excluded.title,
        cvss_vector = excluded.cvss_vector,
        cvss_score = excluded.cvss_score,
        severity = excluded.severity,
        writeup = excluded.writeup,
        treatment_plan = excluded.treatment_plan
`

	_, err = tx.NamedExec(upsertFinding, dbFinding)
	if err != nil {
		return fmt.Errorf("inserting finding %s: %w", dbFinding.Title, err)
	}

	_, err = tx.Exec(`DELETE FROM finding_requests WHERE finding_id = ?`, dbFinding.ID)
	if err != nil {
		return fmt.Errorf("deleting finding requests for finding %s: %w", dbFinding.ID, err)
	}

	if len(domainF.Requests) > 0 {
		insertFindingRequests := `INSERT INTO finding_requests (finding_id, request_id) VALUES (?, ?)`

		stmt, err := tx.Preparex(insertFindingRequests)
		if err != nil {
			return fmt.Errorf("preparing query finding request query: %w", err)
		}
		defer stmt.Close()

		for _, reqID := range domainF.Requests {
			_, err := stmt.Exec(dbFinding.ID, reqID)
			if err != nil {
				return fmt.Errorf("linking finding to request %s: %w", reqID, err)
			}
		}
	}

	return tx.Commit()
}

// UpdateFinding atomically changes only supplied metadata, leaving links untouched.
func (repo *Repository) UpdateFinding(id uuid.UUID, mutation domain.FindingMutation) error {
	columns := []string{}
	args := []any{}
	set := func(column string, value any) {
		columns = append(columns, column+" = ?")
		args = append(args, value)
	}
	if mutation.Title != nil {
		set("title", *mutation.Title)
	}
	if mutation.Severity != nil {
		set("severity", *mutation.Severity)
	}
	if mutation.CVSSVector != nil {
		set("cvss_vector", *mutation.CVSSVector)
	}
	if mutation.CVSSScore != nil {
		set("cvss_score", *mutation.CVSSScore)
	}
	if mutation.WriteUp != nil {
		set("writeup", *mutation.WriteUp)
	}
	if mutation.TreatmentPlan != nil {
		set("treatment_plan", *mutation.TreatmentPlan)
	}
	if mutation.TestCaseIDSet {
		set("test_case_id", mutation.TestCaseID)
	}
	if len(columns) == 0 {
		columns = append(columns, "id = id")
	}
	args = append(args, id)
	result, err := repo.writer.Exec("UPDATE findings SET "+strings.Join(columns, ", ")+" WHERE id = ?", args...)
	if err != nil {
		return fmt.Errorf("updating finding %s: %w", id, err)
	}
	return changedRow(result, sql.ErrNoRows)
}

// ListFindings retrieves all findings with their associated requests, artifacts, and retests.
func (repo *Repository) ListFindings() ([]*domain.Finding, error) {
	type fRequestRow struct {
		FindingID uuid.UUID `db:"finding_id"`
		RequestID uuid.UUID `db:"request_id"`
	}

	type listArtifactRow struct {
		FindingID uuid.UUID `db:"finding_id"`
		dbArtifactMetadata
	}

	type retestRequestRow struct {
		RetestID  uuid.UUID `db:"retest_id"`
		RequestID uuid.UUID `db:"request_id"`
	}

	var dbFs []dbFinding
	var junctionRows []fRequestRow
	var artifactRows []listArtifactRow
	var dbRetests []dbFindingRetest
	var retestReqRows []retestRequestRow

	queryFs := `
		SELECT id, test_case_id, title, cvss_vector, cvss_score, severity, writeup, treatment_plan, created_at 
		FROM findings
		ORDER BY created_at DESC
	`
	queryRequests := `
		SELECT finding_id, request_id 
		FROM finding_requests
	`
	queryArtifacts := `
		SELECT id, finding_id, filename, mime_type, size_bytes, created_at 
		FROM artifacts
		WHERE finding_id IS NOT NULL
		ORDER BY created_at ASC, id ASC
	`
	queryRetests := `
		SELECT id, finding_id, status, note, tested_at, created_at
		FROM finding_retests
		ORDER BY tested_at ASC, id ASC
	`
	queryRetestRequests := `
		SELECT frr.retest_id, frr.request_id
		FROM finding_retest_requests frr
		JOIN request r ON r.id = frr.request_id
		ORDER BY frr.retest_id, r.requested_at ASC, r.id ASC
	`

	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		if err := tx.Select(&dbFs, queryFs); err != nil {
			return fmt.Errorf("listing findings: %w", err)
		}
		if len(dbFs) == 0 {
			return nil
		}
		if err := tx.Select(&junctionRows, queryRequests); err != nil {
			return fmt.Errorf("listing finding requests: %w", err)
		}
		if err := tx.Select(&artifactRows, queryArtifacts); err != nil {
			return fmt.Errorf("listing artifacts: %w", err)
		}
		if err := tx.Select(&dbRetests, queryRetests); err != nil {
			return fmt.Errorf("listing finding retests: %w", err)
		}
		if len(dbRetests) > 0 {
			if err := tx.Select(&retestReqRows, queryRetestRequests); err != nil {
				return fmt.Errorf("listing finding retest requests: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if len(dbFs) == 0 {
		return make([]*domain.Finding, 0), nil
	}

	requestsMap := make(map[uuid.UUID][]uuid.UUID)
	for _, row := range junctionRows {
		requestsMap[row.FindingID] = append(requestsMap[row.FindingID], row.RequestID)
	}

	artifactsMap := make(map[uuid.UUID][]*domain.ArtifactMetadata)
	for _, row := range artifactRows {
		domainMetaPtr := toDomainArtifactMetadata(&row.dbArtifactMetadata)
		artifactsMap[row.FindingID] = append(artifactsMap[row.FindingID], domainMetaPtr)
	}

	retestRequestsMap := make(map[uuid.UUID][]uuid.UUID)
	for _, row := range retestReqRows {
		retestRequestsMap[row.RetestID] = append(retestRequestsMap[row.RetestID], row.RequestID)
	}

	retestsMap := make(map[uuid.UUID][]*domain.Retest)
	for i := range dbRetests {
		retest := toDomainFindingRetest(&dbRetests[i], retestRequestsMap[dbRetests[i].ID])
		retestsMap[retest.FindingID] = append(retestsMap[retest.FindingID], retest)
	}

	result := make([]*domain.Finding, len(dbFs))
	for i, dbF := range dbFs {
		reqs := requestsMap[dbF.ID]
		arts := artifactsMap[dbF.ID]
		retests := retestsMap[dbF.ID]

		result[i] = toDomainFinding(&dbF, reqs, arts, retests)
	}

	return result, nil
}

// DeleteFinding removes a finding from the database.
func (repo *Repository) DeleteFinding(id uuid.UUID) error {
	query := `DELETE FROM findings WHERE id = ?`

	_, err := repo.writer.Exec(query, id)
	if err != nil {
		return fmt.Errorf("deleting finding %s: %w", id, err)
	}

	return nil
}

// dbArtifact represents the full database schema for an artifact, including binary data.
type dbArtifact struct {
	ID         uuid.UUID  `db:"id"`
	TestCaseID *uuid.UUID `db:"test_case_id"`
	FindingID  *uuid.UUID `db:"finding_id"`
	Filename   string     `db:"filename"`
	MimeType   string     `db:"mime_type"`
	Size       int64      `db:"size_bytes"`
	Data       []byte     `db:"data"`
	CreatedAt  time.Time  `db:"created_at"`
}

// dbArtifactMetadata represents the database schema for artifact metadata.
type dbArtifactMetadata struct {
	ID        uuid.UUID `db:"id"`
	Filename  string    `db:"filename"`
	MimeType  string    `db:"mime_type"`
	Size      int64     `db:"size_bytes"`
	CreatedAt time.Time `db:"created_at"`
}

// fromDomainArtifact converts a domain artifact model to a database artifact model.
func fromDomainArtifact(a *domain.Artifact) *dbArtifact {
	return &dbArtifact{
		ID:         a.ID,
		TestCaseID: a.TestCaseID,
		FindingID:  a.FindingID,
		Filename:   a.Filename,
		MimeType:   a.MimeType,
		Size:       a.Size,
		Data:       a.Data,
		CreatedAt:  a.CreatedAt,
	}
}

// toDomainArtifact converts a database artifact model to a domain artifact model.
func toDomainArtifact(dbA *dbArtifact) *domain.Artifact {
	return &domain.Artifact{
		ArtifactMetadata: &domain.ArtifactMetadata{
			ID:        dbA.ID,
			Filename:  dbA.Filename,
			MimeType:  dbA.MimeType,
			Size:      dbA.Size,
			CreatedAt: dbA.CreatedAt,
		},
		TestCaseID: dbA.TestCaseID,
		FindingID:  dbA.FindingID,
		Data:       dbA.Data,
	}
}

// toDomainArtifactMetadata converts a database artifact metadata model to a domain model.
func toDomainArtifactMetadata(dbAM *dbArtifactMetadata) *domain.ArtifactMetadata {
	return &domain.ArtifactMetadata{
		ID:        dbAM.ID,
		Filename:  dbAM.Filename,
		MimeType:  dbAM.MimeType,
		Size:      dbAM.Size,
		CreatedAt: dbAM.CreatedAt,
	}
}

// SaveArtifact persists an artifact in the database.
func (repo *Repository) SaveArtifact(a *domain.Artifact) error {
	dbModel := fromDomainArtifact(a)

	query := `
		INSERT INTO artifacts (id, test_case_id, finding_id, filename, mime_type, size_bytes, data, created_at)
		VALUES (:id, :test_case_id, :finding_id, :filename, :mime_type, :size_bytes, :data, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			filename = excluded.filename,
			mime_type = excluded.mime_type,
			size_bytes = excluded.size_bytes,
			data = excluded.data
	`

	_, err := repo.writer.NamedExec(query, dbModel)
	if err != nil {
		return fmt.Errorf("saving artifact %s: %w", a.ID, err)
	}

	return nil
}

// GetArtifact retrieves an artifact from the database by ID.
func (repo *Repository) GetArtifact(id uuid.UUID) (*domain.Artifact, error) {
	var dbA dbArtifact

	query := `
		SELECT id, test_case_id, finding_id, filename, mime_type, size_bytes, data, created_at 
		FROM artifacts 
		WHERE id = ?
	`

	err := repo.reader.Get(&dbA, query, id)
	if err != nil {
		return nil, fmt.Errorf("getting artifact %s: %w", id, err)
	}

	return toDomainArtifact(&dbA), nil
}

// ListArtifacts retrieves metadata and parent IDs without loading file contents.
func (repo *Repository) ListArtifacts() ([]*domain.Artifact, error) {
	var rows []dbArtifact
	query := `
		SELECT id, test_case_id, finding_id, filename, mime_type, size_bytes, created_at
		FROM artifacts
		ORDER BY created_at DESC, id DESC
	`
	if err := repo.reader.Select(&rows, query); err != nil {
		return nil, fmt.Errorf("listing artifacts: %w", err)
	}
	items := make([]*domain.Artifact, 0, len(rows))
	for _, row := range rows {
		items = append(items, toDomainArtifact(&row))
	}
	return items, nil
}

// DeleteArtifact removes an artifact from the database.
func (repo *Repository) DeleteArtifact(id uuid.UUID) error {
	query := `DELETE FROM artifacts WHERE id = ?`

	_, err := repo.writer.Exec(query, id)
	if err != nil {
		return fmt.Errorf("deleting artifact %s: %w", id, err)
	}

	return nil
}

// linkRequest links a request to a parent, a test case or finding named by
// noun, through junction.
func (repo *Repository) linkRequest(junction, parentColumn, noun string, parentID, reqID uuid.UUID) error {
	result, err := repo.writer.Exec(`INSERT INTO `+junction+` (`+parentColumn+`, request_id) VALUES (?, ?)
		ON CONFLICT(`+parentColumn+`, request_id) DO NOTHING`, parentID, reqID)
	if err != nil {
		return fmt.Errorf("linking request %s to %s %s: %w", reqID, noun, parentID, err)
	}
	return changedRow(result, domain.ErrReportingAlreadyLinked)
}

// unlinkRequest undoes linkRequest.
func (repo *Repository) unlinkRequest(junction, parentColumn, noun string, parentID, reqID uuid.UUID) error {
	result, err := repo.writer.Exec(`DELETE FROM `+junction+` WHERE `+parentColumn+` = ? AND request_id = ?`, parentID, reqID)
	if err != nil {
		return fmt.Errorf("unlinking request %s from %s %s: %w", reqID, noun, parentID, err)
	}
	return changedRow(result, domain.ErrReportingNotLinked)
}

// LinkRequestToTestCase creates an association between a test case and a request.
func (repo *Repository) LinkRequestToTestCase(tcID, reqID uuid.UUID) error {
	return repo.linkRequest("test_case_requests", "test_case_id", "test case", tcID, reqID)
}

// UnlinkRequestFromTestCase removes the association between a test case and a request.
func (repo *Repository) UnlinkRequestFromTestCase(tcID, reqID uuid.UUID) error {
	return repo.unlinkRequest("test_case_requests", "test_case_id", "test case", tcID, reqID)
}

// GetTestCaseRequests retrieves oldest-first traffic summaries linked to a test case.
func (repo *Repository) GetTestCaseRequests(id uuid.UUID) ([]*domain.RequestResponseSummary, error) {
	var rows []*dbRequestResponseSummary
	query := `SELECT ` + trafficSummaryColumns + trafficSummarySource + `
		JOIN test_case_requests ON test_case_requests.request_id = request.id
		WHERE test_case_requests.test_case_id = ?
		ORDER BY request.requested_at ASC, request.id ASC`
	if err := repo.reader.Select(&rows, query, id); err != nil {
		return nil, fmt.Errorf("getting test case requests: %w", err)
	}
	items := make([]*domain.RequestResponseSummary, len(rows))
	for i, row := range rows {
		items[i] = toDomainRequestResponseSummary(row)
	}
	return items, nil
}

// LinkRequestToFinding creates an association between a finding and a request.
func (repo *Repository) LinkRequestToFinding(fID, reqID uuid.UUID) error {
	return repo.linkRequest("finding_requests", "finding_id", "finding", fID, reqID)
}

// UnlinkRequestFromFinding removes the association between a finding and a request.
func (repo *Repository) UnlinkRequestFromFinding(fID, reqID uuid.UUID) error {
	return repo.unlinkRequest("finding_requests", "finding_id", "finding", fID, reqID)
}

// GetFindingRequests retrieves oldest-first traffic summaries linked to a finding.
func (repo *Repository) GetFindingRequests(id uuid.UUID) ([]*domain.RequestResponseSummary, error) {
	var rows []*dbRequestResponseSummary
	query := `SELECT ` + trafficSummaryColumns + trafficSummarySource + `
		JOIN finding_requests ON finding_requests.request_id = request.id
		WHERE finding_requests.finding_id = ?
		ORDER BY request.requested_at ASC, request.id ASC`
	if err := repo.reader.Select(&rows, query, id); err != nil {
		return nil, fmt.Errorf("getting finding requests: %w", err)
	}
	items := make([]*domain.RequestResponseSummary, len(rows))
	for i, row := range rows {
		items[i] = toDomainRequestResponseSummary(row)
	}
	return items, nil
}

// linkedRequestSummaryRow is a traffic summary with the id of the test case
// or finding it is linked to.
type linkedRequestSummaryRow struct {
	ParentID uuid.UUID `db:"parent_id"`
	dbRequestResponseSummary
}

// listLinkedRequests runs one query for the traffic linked through junction
// to every parent, and groups it by parent id, oldest-first within each.
func (repo *Repository) listLinkedRequests(junction, parentColumn string) (map[uuid.UUID][]*domain.RequestResponseSummary, error) {
	var rows []*linkedRequestSummaryRow
	query := `SELECT j.` + parentColumn + ` AS parent_id, ` + trafficSummaryColumns + trafficSummarySource + `
		JOIN ` + junction + ` j ON j.request_id = request.id
		ORDER BY j.` + parentColumn + `, request.requested_at ASC, request.id ASC`
	if err := repo.reader.Select(&rows, query); err != nil {
		return nil, err
	}
	items := make(map[uuid.UUID][]*domain.RequestResponseSummary)
	for _, row := range rows {
		items[row.ParentID] = append(items[row.ParentID], toDomainRequestResponseSummary(&row.dbRequestResponseSummary))
	}
	return items, nil
}

// ListTestCaseRequests retrieves the traffic summaries linked to every test
// case in one query, keyed by test case id, oldest-first within each.
func (repo *Repository) ListTestCaseRequests() (map[uuid.UUID][]*domain.RequestResponseSummary, error) {
	items, err := repo.listLinkedRequests("test_case_requests", "test_case_id")
	if err != nil {
		return nil, fmt.Errorf("listing test case requests: %w", err)
	}
	return items, nil
}

// ListFindingRequests retrieves the traffic summaries linked to every finding
// in one query, keyed by finding id, oldest-first within each.
func (repo *Repository) ListFindingRequests() (map[uuid.UUID][]*domain.RequestResponseSummary, error) {
	items, err := repo.listLinkedRequests("finding_requests", "finding_id")
	if err != nil {
		return nil, fmt.Errorf("listing finding requests: %w", err)
	}
	return items, nil
}

// linkedRequestIDRow is a linked request id with the id of the test case or
// finding it is linked to.
type linkedRequestIDRow struct {
	ParentID  uuid.UUID `db:"parent_id"`
	RequestID uuid.UUID `db:"request_id"`
}

// listLinkedRequestIDs runs one query for the request ids linked through
// junction to every parent, and groups them by parent id, oldest-first within
// each.
func (repo *Repository) listLinkedRequestIDs(junction, parentColumn string) (map[uuid.UUID][]uuid.UUID, error) {
	var rows []linkedRequestIDRow
	query := `SELECT j.` + parentColumn + ` AS parent_id, j.request_id AS request_id
		FROM ` + junction + ` j
		JOIN request ON request.id = j.request_id
		ORDER BY j.` + parentColumn + `, request.requested_at ASC, request.id ASC`
	if err := repo.reader.Select(&rows, query); err != nil {
		return nil, err
	}
	items := make(map[uuid.UUID][]uuid.UUID)
	for _, row := range rows {
		items[row.ParentID] = append(items[row.ParentID], row.RequestID)
	}
	return items, nil
}

// ListTestCaseRequestIDs retrieves the request IDs linked to every test case
// in one query, keyed by test case id, oldest-first within each.
func (repo *Repository) ListTestCaseRequestIDs() (map[uuid.UUID][]uuid.UUID, error) {
	items, err := repo.listLinkedRequestIDs("test_case_requests", "test_case_id")
	if err != nil {
		return nil, fmt.Errorf("listing test case request ids: %w", err)
	}
	return items, nil
}

// ListFindingRequestIDs retrieves the request IDs linked to every finding in
// one query, keyed by finding id, oldest-first within each.
func (repo *Repository) ListFindingRequestIDs() (map[uuid.UUID][]uuid.UUID, error) {
	items, err := repo.listLinkedRequestIDs("finding_requests", "finding_id")
	if err != nil {
		return nil, fmt.Errorf("listing finding request ids: %w", err)
	}
	return items, nil
}

// retestTimeLayout is fixed-width UTC RFC3339Nano so SQLite's
// ORDER BY tested_at ASC, id ASC matches exact chronological order.
const retestTimeLayout = "2006-01-02T15:04:05.000000000Z"

type retestTimestamp struct {
	time.Time
}

func parseRetestTimestamp(raw string) (time.Time, error) {
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("parsing retest timestamp %q", raw)
}

func (ts *retestTimestamp) Scan(src any) error {
	switch v := src.(type) {
	case time.Time:
		ts.Time = v.UTC()
		return nil
	case string:
		parsed, err := parseRetestTimestamp(v)
		if err != nil {
			return err
		}
		ts.Time = parsed
		return nil
	case []byte:
		parsed, err := parseRetestTimestamp(string(v))
		if err != nil {
			return err
		}
		ts.Time = parsed
		return nil
	default:
		return fmt.Errorf("unsupported retest timestamp type %T", src)
	}
}

type dbFindingRetest struct {
	ID        uuid.UUID           `db:"id"`
	FindingID uuid.UUID           `db:"finding_id"`
	Status    domain.RetestStatus `db:"status"`
	Note      string              `db:"note"`
	TestedAt  retestTimestamp     `db:"tested_at"`
	CreatedAt retestTimestamp     `db:"created_at"`
}

func toDomainFindingRetest(row *dbFindingRetest, requests []uuid.UUID) *domain.Retest {
	if requests == nil {
		requests = make([]uuid.UUID, 0)
	}
	return &domain.Retest{
		ID:        row.ID,
		FindingID: row.FindingID,
		Status:    row.Status,
		Note:      row.Note,
		Requests:  requests,
		TestedAt:  row.TestedAt.Time,
		CreatedAt: row.CreatedAt.Time,
	}
}

// GetFindingRetest retrieves a single retest belonging to findingID with its
// linked request IDs ordered oldest-first.
func (repo *Repository) GetFindingRetest(findingID, retestID uuid.UUID) (*domain.Retest, error) {
	var row dbFindingRetest
	requestIDs := make([]uuid.UUID, 0)

	queryRetest := `
		SELECT id, finding_id, status, note, tested_at, created_at
		FROM finding_retests
		WHERE finding_id = ? AND id = ?
	`
	queryRequests := `
		SELECT frr.request_id
		FROM finding_retest_requests frr
		JOIN request r ON r.id = frr.request_id
		WHERE frr.retest_id = ?
		ORDER BY r.requested_at ASC, r.id ASC
	`

	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		if err := tx.Get(&row, queryRetest, findingID, retestID); err != nil {
			return fmt.Errorf("getting finding retest %s: %w", retestID, err)
		}
		if err := tx.Select(&requestIDs, queryRequests, retestID); err != nil {
			return fmt.Errorf("getting requests for finding retest %s: %w", retestID, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return toDomainFindingRetest(&row, requestIDs), nil
}

// ListFindingRetests retrieves all retests for findingID ordered by
// (tested_at ASC, id ASC), each with its linked request IDs oldest-first.
func (repo *Repository) ListFindingRetests(findingID uuid.UUID) ([]*domain.Retest, error) {
	type retestRequestRow struct {
		RetestID  uuid.UUID `db:"retest_id"`
		RequestID uuid.UUID `db:"request_id"`
	}

	var rows []dbFindingRetest
	var reqRows []retestRequestRow

	queryRetests := `
		SELECT id, finding_id, status, note, tested_at, created_at
		FROM finding_retests
		WHERE finding_id = ?
		ORDER BY tested_at ASC, id ASC
	`
	queryRequests := `
		SELECT frr.retest_id, frr.request_id
		FROM finding_retest_requests frr
		JOIN finding_retests fr ON fr.id = frr.retest_id
		JOIN request r ON r.id = frr.request_id
		WHERE fr.finding_id = ?
		ORDER BY frr.retest_id, r.requested_at ASC, r.id ASC
	`

	err := repo.inReadTx(func(tx *sqlx.Tx) error {
		if err := tx.Select(&rows, queryRetests, findingID); err != nil {
			return fmt.Errorf("listing retests for finding %s: %w", findingID, err)
		}
		if len(rows) == 0 {
			return nil
		}
		if err := tx.Select(&reqRows, queryRequests, findingID); err != nil {
			return fmt.Errorf("listing retest requests for finding %s: %w", findingID, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	requestsMap := make(map[uuid.UUID][]uuid.UUID)
	for _, r := range reqRows {
		requestsMap[r.RetestID] = append(requestsMap[r.RetestID], r.RequestID)
	}

	result := make([]*domain.Retest, len(rows))
	for i := range rows {
		result[i] = toDomainFindingRetest(&rows[i], requestsMap[rows[i].ID])
	}
	return result, nil
}

// SaveFindingRetest inserts a finding retest and its initial request links in
// one transaction.
func (repo *Repository) SaveFindingRetest(retest *domain.Retest) error {
	testedAt := retest.TestedAt
	if testedAt.IsZero() {
		testedAt = time.Now().UTC()
	}
	createdAt := retest.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	return repo.inTx(func(tx *sqlx.Tx) error {
		_, err := tx.Exec(`
			INSERT INTO finding_retests (id, finding_id, status, note, tested_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, retest.ID, retest.FindingID, retest.Status, retest.Note,
			testedAt.UTC().Format(retestTimeLayout),
			createdAt.UTC().Format(retestTimeLayout))
		if err != nil {
			return fmt.Errorf("inserting finding retest %s: %w", retest.ID, err)
		}
		if len(retest.Requests) > 0 {
			stmt, err := tx.Preparex(`INSERT INTO finding_retest_requests (retest_id, request_id) VALUES (?, ?) ON CONFLICT(retest_id, request_id) DO NOTHING`)
			if err != nil {
				return fmt.Errorf("preparing finding retest request link query: %w", err)
			}
			defer stmt.Close()
			for _, reqID := range retest.Requests {
				if _, err := stmt.Exec(retest.ID, reqID); err != nil {
					return fmt.Errorf("linking finding retest %s to request %s: %w", retest.ID, reqID, err)
				}
			}
		}
		return nil
	})
}

// UpdateFindingRetest atomically updates only supplied fields of a retest,
// leaving request links untouched.
func (repo *Repository) UpdateFindingRetest(findingID, retestID uuid.UUID, mutation domain.RetestMutation) error {
	columns := []string{}
	args := []any{}
	set := func(column string, value any) {
		columns = append(columns, column+" = ?")
		args = append(args, value)
	}
	if mutation.Status != nil {
		set("status", *mutation.Status)
	}
	if mutation.Note != nil {
		set("note", *mutation.Note)
	}
	if mutation.TestedAt != nil {
		set("tested_at", mutation.TestedAt.UTC().Format(retestTimeLayout))
	}
	if len(columns) == 0 {
		columns = append(columns, "id = id")
	}
	args = append(args, retestID, findingID)
	result, err := repo.writer.Exec("UPDATE finding_retests SET "+strings.Join(columns, ", ")+" WHERE id = ? AND finding_id = ?", args...)
	if err != nil {
		return fmt.Errorf("updating finding retest %s: %w", retestID, err)
	}
	return changedRow(result, sql.ErrNoRows)
}

// DeleteFindingRetest removes a finding retest belonging to findingID.
func (repo *Repository) DeleteFindingRetest(findingID, retestID uuid.UUID) error {
	result, err := repo.writer.Exec(`DELETE FROM finding_retests WHERE id = ? AND finding_id = ?`, retestID, findingID)
	if err != nil {
		return fmt.Errorf("deleting finding retest %s: %w", retestID, err)
	}
	return changedRow(result, sql.ErrNoRows)
}

// LinkRequestToFindingRetest associates a request with a finding retest inside
// one transaction after verifying the retest belongs to findingID.
func (repo *Repository) LinkRequestToFindingRetest(findingID, retestID, requestID uuid.UUID) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		var exists int
		if err := tx.Get(&exists, `SELECT 1 FROM finding_retests WHERE id = ? AND finding_id = ?`, retestID, findingID); err != nil {
			return fmt.Errorf("checking finding retest %s: %w", retestID, err)
		}
		result, err := tx.Exec(`INSERT INTO finding_retest_requests (retest_id, request_id) VALUES (?, ?)
			ON CONFLICT(retest_id, request_id) DO NOTHING`, retestID, requestID)
		if err != nil {
			return fmt.Errorf("linking request %s to finding retest %s: %w", requestID, retestID, err)
		}
		return changedRow(result, domain.ErrReportingAlreadyLinked)
	})
}

// UnlinkRequestFromFindingRetest removes the association between a request and
// a finding retest inside one transaction after verifying the retest belongs to
// findingID.
func (repo *Repository) UnlinkRequestFromFindingRetest(findingID, retestID, requestID uuid.UUID) error {
	return repo.inTx(func(tx *sqlx.Tx) error {
		var exists int
		if err := tx.Get(&exists, `SELECT 1 FROM finding_retests WHERE id = ? AND finding_id = ?`, retestID, findingID); err != nil {
			return fmt.Errorf("checking finding retest %s: %w", retestID, err)
		}
		result, err := tx.Exec(`DELETE FROM finding_retest_requests WHERE retest_id = ? AND request_id = ?`, retestID, requestID)
		if err != nil {
			return fmt.Errorf("unlinking request %s from finding retest %s: %w", requestID, retestID, err)
		}
		return changedRow(result, domain.ErrReportingNotLinked)
	})
}

// GetFindingRetestRequests retrieves oldest-first traffic summaries linked to a
// finding retest.
func (repo *Repository) GetFindingRetestRequests(retestID uuid.UUID) ([]*domain.RequestResponseSummary, error) {
	var rows []*dbRequestResponseSummary
	query := `SELECT ` + trafficSummaryColumns + trafficSummarySource + `
		JOIN finding_retest_requests ON finding_retest_requests.request_id = request.id
		WHERE finding_retest_requests.retest_id = ?
		ORDER BY request.requested_at ASC, request.id ASC`
	if err := repo.reader.Select(&rows, query, retestID); err != nil {
		return nil, fmt.Errorf("getting finding retest requests: %w", err)
	}
	items := make([]*domain.RequestResponseSummary, len(rows))
	for i, row := range rows {
		items[i] = toDomainRequestResponseSummary(row)
	}
	return items, nil
}

// ListFindingRetestRequestsByFinding retrieves oldest-first traffic summaries
// linked to every retest of findingID, keyed by retest id.
func (repo *Repository) ListFindingRetestRequestsByFinding(findingID uuid.UUID) (map[uuid.UUID][]*domain.RequestResponseSummary, error) {
	var rows []*linkedRequestSummaryRow
	query := `SELECT j.retest_id AS parent_id, ` + trafficSummaryColumns + trafficSummarySource + `
		JOIN finding_retest_requests j ON j.request_id = request.id
		WHERE j.retest_id IN (SELECT id FROM finding_retests WHERE finding_id = ?)
		ORDER BY j.retest_id, request.requested_at ASC, request.id ASC`
	if err := repo.reader.Select(&rows, query, findingID); err != nil {
		return nil, fmt.Errorf("listing finding retest requests for finding %s: %w", findingID, err)
	}
	items := make(map[uuid.UUID][]*domain.RequestResponseSummary)
	for _, row := range rows {
		items[row.ParentID] = append(items[row.ParentID], toDomainRequestResponseSummary(&row.dbRequestResponseSummary))
	}
	return items, nil
}

// ListFindingRetestRequests retrieves oldest-first traffic summaries linked to
// every finding retest in one query, keyed by retest id.
func (repo *Repository) ListFindingRetestRequests() (map[uuid.UUID][]*domain.RequestResponseSummary, error) {
	items, err := repo.listLinkedRequests("finding_retest_requests", "retest_id")
	if err != nil {
		return nil, fmt.Errorf("listing finding retest requests: %w", err)
	}
	return items, nil
}
