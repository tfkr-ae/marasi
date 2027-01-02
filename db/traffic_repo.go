package db

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.TrafficRepository = (*Repository)(nil)

// dbRequestResponse represents a combined request and response entry as stored in the database.
// It differs from the domain.ProxyRequest and domain.ProxyResponse by using sql.Null* types
// for fields that might be absent (e.g., response details if a request hasn't received a response yet)
// and combines both request and response data into a single struct for database operations.
type dbRequestResponse struct {
	// Request
	ID          uuid.UUID     `db:"id"`
	Number      sql.NullInt64 `db:"number"`
	Scheme      string        `db:"scheme"`
	Method      string        `db:"method"`
	Host        string        `db:"host"`
	Path        string        `db:"path"`
	RequestRaw  []byte        `db:"request_raw"`
	RequestedAt time.Time     `db:"requested_at"`

	// Response
	Status      sql.NullString `db:"status"`
	StatusCode  sql.NullInt64  `db:"status_code"`
	ResponseRaw []byte         `db:"response_raw"`
	ContentType sql.NullString `db:"content_type"`
	Length      sql.NullString `db:"length"`
	RespondedAt sql.NullTime   `db:"responded_at"`
	// Route snapshot, NULL when the pair has none
	// (db/migrations/00026_pair_route.sql).
	UpstreamProxyName    sql.NullString `db:"upstream_proxy_name"`
	UpstreamProxyAddress sql.NullString `db:"upstream_proxy_address"`
	// Protocols on each leg (db/migrations/00028_pair_protocols.sql). A
	// response write leaves OriginProtocol alone when it is NULL.
	ClientProtocol string         `db:"client_protocol"`
	OriginProtocol sql.NullString `db:"origin_protocol"`

	// Common
	Metadata  Metadata       `db:"metadata"`
	Note      sql.NullString `db:"note"`
	Highlight sql.NullInt64  `db:"highlight"`
	dbStreamedState
	// GRPCStatus is NULL for a pair that is not gRPC
	// (db/migrations/00032_pair_grpc_status.sql).
	GRPCStatus sql.NullInt64 `db:"grpc_status"`
	dbIndexCut
}

// dbRequestResponseSummary represents a summarized version of a request and response entry
// for database queries where raw request/response bodies are not needed.
// It uses sql.Null* types for potentially absent response fields, similar to dbRequestResponse.
type dbRequestResponseSummary struct {
	// Request
	ID          uuid.UUID     `db:"id"`
	Number      sql.NullInt64 `db:"number"`
	Scheme      string        `db:"scheme"`
	Method      string        `db:"method"`
	Host        string        `db:"host"`
	Path        string        `db:"path"`
	RequestedAt time.Time     `db:"requested_at"`

	// Response
	Status      sql.NullString `db:"status"`
	StatusCode  sql.NullInt64  `db:"status_code"`
	ContentType sql.NullString `db:"content_type"`
	Length      sql.NullString `db:"length"`
	RespondedAt sql.NullTime   `db:"responded_at"`
	// Route snapshot, NULL when the pair has none
	// (db/migrations/00026_pair_route.sql).
	UpstreamProxyName    sql.NullString `db:"upstream_proxy_name"`
	UpstreamProxyAddress sql.NullString `db:"upstream_proxy_address"`
	// Protocols on each leg (db/migrations/00028_pair_protocols.sql). A
	// response write leaves OriginProtocol alone when it is NULL.
	ClientProtocol string         `db:"client_protocol"`
	OriginProtocol sql.NullString `db:"origin_protocol"`

	// Common
	Metadata  Metadata      `db:"metadata"`
	HasNote   bool          `db:"has_note"`
	Highlight sql.NullInt64 `db:"highlight"`
	dbStreamedState
	// GRPCStatus is as in dbRequestResponse.
	GRPCStatus sql.NullInt64 `db:"grpc_status"`
	dbIndexCut
}

// noteJoin attaches each pair's note row to a read of request so has_note can
// be derived without storing it in request.metadata.
const noteJoin = ` LEFT JOIN notes ON notes.request_id = request.id`

// hasNoteExpr evaluates to 1 when the joined notes row holds a non-empty note
// for the pair, and 0 otherwise, matching the semantics of the dropped
// note_inserted / note_updated / note_deleted triggers.
const hasNoteExpr = `(notes.note IS NOT NULL AND notes.note != '') AS has_note`

// applyDerivedHasNote returns metadata with has_note derived from hasNote:
// float64(1) (JSON number 1) when true, and absent when false so any legacy
// $.has_note left in request.metadata from older projects never surfaces.
func applyDerivedHasNote(metadata map[string]any, hasNote bool) map[string]any {
	if metadata == nil {
		metadata = make(map[string]any)
	}
	if hasNote {
		metadata["has_note"] = float64(1)
	} else {
		delete(metadata, "has_note")
	}
	return metadata
}

// withoutManagedMetadata returns metadata without keys Marasi derives on read
// (currently has_note), copying only when a managed key is present so callers'
// maps are never mutated.
func withoutManagedMetadata(metadata map[string]any) map[string]any {
	if _, has := metadata["has_note"]; !has {
		return metadata
	}
	clean := make(map[string]any, len(metadata)-1)
	for k, v := range metadata {
		if k == "has_note" {
			continue
		}
		clean[k] = v
	}
	return clean
}

// derivedMetadata returns the summary's metadata with has_note derived from
// HasNote, caching the result on s.Metadata.
func (s *dbRequestResponseSummary) derivedMetadata() map[string]any {
	meta := applyDerivedHasNote(map[string]any(s.Metadata), s.HasNote)
	s.Metadata = Metadata(meta)
	return meta
}

type dbNoteSummary struct {
	dbRequestResponseSummary
	Note string `db:"note"`
}

// toDomainProxyRequest converts a dbRequestResponse into a domain.ProxyRequest.
func toDomainProxyRequest(dbReqRes *dbRequestResponse) *domain.ProxyRequest {
	return &domain.ProxyRequest{
		ID:          dbReqRes.ID,
		Number:      dbReqRes.Number.Int64,
		Scheme:      dbReqRes.Scheme,
		Method:      dbReqRes.Method,
		Host:        dbReqRes.Host,
		Path:        dbReqRes.Path,
		Raw:         dbReqRes.RequestRaw,
		RequestedAt: dbReqRes.RequestedAt,
		Metadata:    map[string]any(dbReqRes.Metadata),

		ClientProtocol: dbReqRes.ClientProtocol,
		OriginProtocol: dbReqRes.OriginProtocol.String,
	}
}

// toDomainProxyResponse converts a dbRequestResponse into a domain.ProxyResponse.
// It safely extracts values from sql.Null* types.
func toDomainProxyResponse(dbReqRes *dbRequestResponse) *domain.ProxyResponse {
	resp := &domain.ProxyResponse{
		ID:         dbReqRes.ID,
		Raw:        dbReqRes.ResponseRaw,
		Metadata:   map[string]any(dbReqRes.Metadata),
		GRPCStatus: nullInt(dbReqRes.GRPCStatus),
	}

	if dbReqRes.Status.Valid {
		resp.Status = dbReqRes.Status.String
	}

	if dbReqRes.StatusCode.Valid {
		resp.StatusCode = int(dbReqRes.StatusCode.Int64)
	}

	if dbReqRes.ContentType.Valid {
		resp.ContentType = dbReqRes.ContentType.String
	}

	// A pair with no response stores a NULL length (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md) and reads
	// as "0", as it did when the column defaulted to '0'.
	resp.Length = cmp.Or(dbReqRes.Length.String, "0")

	if dbReqRes.RespondedAt.Valid {
		resp.RespondedAt = dbReqRes.RespondedAt.Time
	}
	return resp
}

// toDomainRequestResponseRow converts a dbRequestResponse into a domain.RequestResponseRow,
// combining both request and response details, and handling the note field.
func toDomainRequestResponseRow(dbReqRes *dbRequestResponse) *domain.RequestResponseRow {
	hasNote := dbReqRes.Note.Valid && dbReqRes.Note.String != ""
	dbReqRes.Metadata = Metadata(applyDerivedHasNote(map[string]any(dbReqRes.Metadata), hasNote))
	req := toDomainProxyRequest(dbReqRes)
	resp := toDomainProxyResponse(dbReqRes)

	row := &domain.RequestResponseRow{
		Request:  *req,
		Response: *resp,
		Metadata: map[string]any(dbReqRes.Metadata),
	}

	if dbReqRes.Note.Valid {
		row.Note = dbReqRes.Note.String
	}
	row.Highlight = nullInt(dbReqRes.Highlight)
	row.Route = routeOf(dbReqRes.UpstreamProxyName, dbReqRes.UpstreamProxyAddress)
	row.Streamed = dbReqRes.state()
	row.IndexCut = dbReqRes.indexCut()

	return row
}

// nullInt returns a read integer column, or nil when it is NULL.
func nullInt(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// routeOf returns a read route snapshot, or nil when the pair has none.
func routeOf(name, address sql.NullString) *domain.RouteSnapshot {
	if !name.Valid {
		return nil
	}
	return &domain.RouteSnapshot{Name: name.String, Address: address.String}
}

// toDomainRequestResponseSummary converts a dbRequestResponseSummary into a domain.RequestResponseSummary,
// extracting relevant fields for a high-level overview.
func toDomainRequestResponseSummary(dbSummary *dbRequestResponseSummary) *domain.RequestResponseSummary {
	reqResSummary := &domain.RequestResponseSummary{
		ID:          dbSummary.ID,
		Number:      dbSummary.Number.Int64,
		Scheme:      dbSummary.Scheme,
		Method:      dbSummary.Method,
		Host:        dbSummary.Host,
		Path:        dbSummary.Path,
		RequestedAt: dbSummary.RequestedAt,
		Metadata:    dbSummary.derivedMetadata(),

		ClientProtocol: dbSummary.ClientProtocol,
		OriginProtocol: dbSummary.OriginProtocol.String,
	}

	if dbSummary.Status.Valid {
		reqResSummary.Status = dbSummary.Status.String
	}

	if dbSummary.StatusCode.Valid {
		reqResSummary.StatusCode = int(dbSummary.StatusCode.Int64)
	}

	if dbSummary.ContentType.Valid {
		reqResSummary.ContentType = dbSummary.ContentType.String
	}

	// A pair with no response stores a NULL length (docs/adr/2026-10-14-traffic-lists-sort-by-any-ledger-column.md) and reads
	// as "0", as it did when the column defaulted to '0'.
	reqResSummary.Length = cmp.Or(dbSummary.Length.String, "0")

	if dbSummary.RespondedAt.Valid {
		reqResSummary.RespondedAt = dbSummary.RespondedAt.Time
	}
	reqResSummary.Highlight = nullInt(dbSummary.Highlight)
	reqResSummary.Route = routeOf(dbSummary.UpstreamProxyName, dbSummary.UpstreamProxyAddress)
	reqResSummary.Streamed = dbSummary.state()
	reqResSummary.GRPCStatus = nullInt(dbSummary.GRPCStatus)
	reqResSummary.IndexCut = dbSummary.indexCut()

	return reqResSummary
}

// InsertRequest inserts a new domain.ProxyRequest into the database.
// A request with no Number takes the next pair number, and req.Number is
// set to it.
func (repo *Repository) InsertRequest(req *domain.ProxyRequest) error {
	return repo.insertRequestFast(req)
}

// InsertResponse updates an existing request entry with response details.
// It expects a domain.ProxyResponse and uses its ID to locate and update the corresponding row.
// A pair that no longer exists, deleted while in flight, gets no row and
// returns an error wrapping domain.ErrPairNotFound.
// The response metadata is merged into the stored metadata with json_patch
// (RFC 7396), so a key set while the pair was in flight survives; a null
// value in the response metadata deletes its key.
func (repo *Repository) InsertResponse(resp *domain.ProxyResponse) error {
	return repo.insertResponseFast(resp)
}

// pairRowSelect reads whole pairs into a dbRequestResponse.
const pairRowSelect = `SELECT
			  r.id, r.scheme, r.method, r.host, r.path, r.request_raw, r.requested_at,
			  r.status, r.status_code, r.response_raw, r.content_type, r.length, r.responded_at,
			  r.upstream_proxy_name, r.upstream_proxy_address,
			  r.client_protocol, r.origin_protocol,
			  r.request_framing, r.response_framing, r.request_stream_ending, r.response_stream_ending, r.grpc_status,
			  r.metadata, n.note, h.highlight, pn.number, ` + indexCutColumns + `
			  FROM request r
			  LEFT JOIN notes n ON r.id = n.request_id
			  LEFT JOIN pair_highlight h ON h.request_id = r.id
			  LEFT JOIN pair_number pn ON pn.request_id = r.id
			  LEFT JOIN traffic_index_key index_cut ON index_cut.request_id = r.id`

// GetRequestResponseRow retrieves a complete request-response pair, including any associated note,
// for a given request ID. It returns a domain.RequestResponseRow.
func (repo *Repository) GetRequestResponseRow(id uuid.UUID) (*domain.RequestResponseRow, error) {
	var dbRow dbRequestResponse
	query := pairRowSelect + ` WHERE r.id = ?`

	err := repo.reader.Get(&dbRow, query, id)
	if err != nil {
		return nil, fmt.Errorf("getting request & response with id %s: %w", id, err)
	}

	return toDomainRequestResponseRow(&dbRow), nil
}

// GetRequestResponseRows retrieves multiple complete request-response pairs,
// including any associated notes, for a slice of request IDs in a single query.
func (repo *Repository) GetRequestResponseRows(ids []uuid.UUID) ([]*domain.RequestResponseRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	query := pairRowSelect + ` WHERE r.id IN (?)`

	query, args, err := sqlx.In(query, ids)
	if err != nil {
		return nil, fmt.Errorf("binding slice args for request rows: %w", err)
	}

	query = repo.reader.Rebind(query)

	var dbRows []*dbRequestResponse
	err = repo.reader.Select(&dbRows, query, args...)
	if err != nil {
		return nil, fmt.Errorf("getting bulk request & responses: %w", err)
	}

	rowMap := make(map[uuid.UUID]*domain.RequestResponseRow, len(dbRows))
	for _, row := range dbRows {
		rowMap[row.ID] = toDomainRequestResponseRow(row)
	}

	reqRows := make([]*domain.RequestResponseRow, 0, len(ids))
	for _, id := range ids {
		if domainRow, exists := rowMap[id]; exists {
			reqRows = append(reqRows, domainRow)
		}
	}

	return reqRows, nil
}

// GetRequestResponseSummary retrieves a list of summarized request-response entries.
// It excludes raw request/response bodies for efficiency.
func (repo *Repository) GetRequestResponseSummary() ([]*domain.RequestResponseSummary, error) {
	var dbSummary []*dbRequestResponseSummary
	query := `SELECT ` + trafficSummaryColumns + trafficSummarySource + `
			  ORDER BY id ASC`

	err := repo.reader.Select(&dbSummary, query)
	if err != nil {
		return nil, fmt.Errorf("getting request & response summary: %w", err)
	}

	reqResSummary := make([]*domain.RequestResponseSummary, len(dbSummary))
	for i, row := range dbSummary {
		reqResSummary[i] = toDomainRequestResponseSummary(row)
	}
	return reqResSummary, nil
}

// GetMetadata retrieves the metadata map for a specific request ID, deriving
// has_note from the notes table.
func (repo *Repository) GetMetadata(id uuid.UUID) (map[string]any, error) {
	var row struct {
		Metadata Metadata `db:"metadata"`
		HasNote  bool     `db:"has_note"`
	}
	query := `SELECT r.metadata, (n.note IS NOT NULL AND n.note != '') AS has_note
		FROM request r
		LEFT JOIN notes n ON n.request_id = r.id
		WHERE r.id = ?`

	err := repo.reader.Get(&row, query, id)
	if err != nil {
		return nil, fmt.Errorf("selecting metadata for request %v: %w", id, err)
	}

	return applyDerivedHasNote(map[string]any(row.Metadata), row.HasNote), nil
}

// UpdateMetadata updates the metadata for one or more requests identified by their IDs.
// All requests and their index rows are updated in one transaction.
func (repo *Repository) UpdateMetadata(metadata map[string]any, ids ...uuid.UUID) error {
	dbMeta := Metadata(withoutManagedMetadata(metadata))
	query := `UPDATE request SET metadata = ? WHERE id = ?`

	return repo.inTx(func(tx *sqlx.Tx) error {
		for _, id := range ids {
			result, err := tx.Exec(query, dbMeta, id)
			if err != nil {
				return fmt.Errorf("updating metadata %v for %v: %w", dbMeta, id, err)
			}
			rowsAffected, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("updating metadata %v for %v: %w", dbMeta, id, err)
			}
			if rowsAffected == 0 {
				// No such request: nothing changed, so there is nothing to index.
				continue
			}
			if err := indexAnnotations(tx, id); err != nil {
				return fmt.Errorf("updating metadata %v for %v: %w", dbMeta, id, err)
			}
			if err := syncIntercepted(tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetNote retrieves the user-created note associated with a specific request ID.
func (repo *Repository) GetNote(requestID uuid.UUID) (string, error) {
	var note string
	query := `SELECT note FROM notes WHERE request_id = ?`

	err := repo.reader.Get(&note, query, requestID)

	if err != nil {
		return "", fmt.Errorf("getting note for request %s: %w", requestID, err)
	}

	return note, nil
}

// UpdateNote creates or updates a user-created note for a specific request ID.
// If a note already exists for the request, it will be updated; otherwise, a new note will be inserted.
// The pair's annotation index row is rebuilt in the same transaction.
func (repo *Repository) UpdateNote(requestID uuid.UUID, note string) error {
	query := `INSERT INTO notes (request_id, note, created_at)
              VALUES (?, ?, CURRENT_TIMESTAMP)
              ON CONFLICT(request_id)
			  DO UPDATE SET
				note = excluded.note,
				created_at = CURRENT_TIMESTAMP;`

	err := repo.inTx(func(tx *sqlx.Tx) error {
		if _, err := tx.Exec(query, requestID, note); err != nil {
			return err
		}
		return indexAnnotations(tx, requestID)
	})
	if err != nil {
		return fmt.Errorf("updating note for request %s: %w", requestID, err)
	}
	return nil
}

// DeleteNote removes the note row for a request ID and rebuilds the pair's
// annotation index row in the same transaction.
func (repo *Repository) DeleteNote(requestID uuid.UUID) error {
	err := repo.inTx(func(tx *sqlx.Tx) error {
		result, err := tx.Exec(`DELETE FROM notes WHERE request_id = ?`, requestID)
		if err != nil {
			return err
		}
		if err := changedRow(result, sql.ErrNoRows); err != nil {
			return err
		}
		return indexAnnotations(tx, requestID)
	})
	if err != nil {
		return fmt.Errorf("deleting note for request %s: %w", requestID, err)
	}
	return nil
}

// inTx runs fn in a write transaction on the writer pool and commits when fn succeeds.
func (repo *Repository) inTx(fn func(tx *sqlx.Tx) error) error {
	return repo.inTxContext(context.Background(), fn)
}

// inTxContext runs fn in a write transaction on the writer pool bound to ctx:
// when ctx ends, the statements fn runs with ctx are interrupted and the
// transaction rolls back.
func (repo *Repository) inTxContext(ctx context.Context, fn func(tx *sqlx.Tx) error) error {
	tx, err := repo.writer.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// inReadTx runs fn in a read-only snapshot transaction on the reader pool.
func (repo *Repository) inReadTx(fn func(tx *sqlx.Tx) error) error {
	return repo.inReadTxContext(context.Background(), fn)
}

// inReadTxContext runs fn in a read-only snapshot transaction on the reader
// pool bound to ctx, so multi-statement reads see one consistent WAL snapshot
// without waiting for the writer.
func (repo *Repository) inReadTxContext(ctx context.Context, fn func(tx *sqlx.Tx) error) error {
	tx, err := repo.reader.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

// ListNotes returns a newest-first page of summaries that have a non-empty note.
func (repo *Repository) ListNotes(cursor *uuid.UUID, limit int) ([]*domain.RequestResponseSummary, *uuid.UUID, error) {
	query := `SELECT ` + trafficSummaryColumns + `, notes.note
			  FROM request
			  JOIN notes ON notes.request_id = request.id` + highlightJoin + numberJoin + indexCutJoin + `
			  WHERE notes.note IS NOT NULL AND notes.note != ''`
	args := make([]any, 0, 2)
	if cursor != nil {
		query += ` AND request.id < ?`
		args = append(args, *cursor)
	}
	query += ` ORDER BY request.id DESC LIMIT ?`
	args = append(args, limit+1)

	var rows []*dbNoteSummary
	err := repo.reader.Select(&rows, query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("listing notes: %w", err)
	}

	rows, nextCursor := trimPage(rows, limit, func(row *dbNoteSummary) uuid.UUID { return row.ID })

	items := make([]*domain.RequestResponseSummary, len(rows))
	for i, row := range rows {
		item := toDomainRequestResponseSummary(&row.dbRequestResponseSummary)
		item.Note = row.Note
		items[i] = item
	}
	return items, nextCursor, nil
}

// SearchByMetadata retrieves requests where the value at the specified JSON path matches the provided value.
func (repo *Repository) SearchByMetadata(path string, value any) ([]*domain.RequestResponseSummary, error) {
	var dbSummary []*dbRequestResponseSummary
	query := `SELECT ` + trafficSummaryColumns + trafficSummarySource + `
			  WHERE json_extract(metadata, ?) = ?
			  ORDER BY id ASC`

	err := repo.reader.Select(&dbSummary, query, path, value)
	if err != nil {
		return nil, fmt.Errorf("searching metadata with path %s: %w", path, err)
	}

	reqResSummary := make([]*domain.RequestResponseSummary, len(dbSummary))
	for i, row := range dbSummary {
		reqResSummary[i] = toDomainRequestResponseSummary(row)
	}
	return reqResSummary, nil
}

// CountContentTypes returns every distinct response content type with its row
// count. NULL and empty content types are grouped under "". Once the sitemap
// job is complete the counts are the sums of the origins' sitemap buckets, one
// range read; until then they are grouped from the pairs themselves.
// sourceExclusion leaves out the pairs sent from those sources; an invalid
// one returns a *domain.QueryError.
func (repo *Repository) CountContentTypes(sourceExclusion []string) (domain.ContentTypeCounts, error) {
	return repo.CountContentTypesContext(context.Background(), sourceExclusion)
}

// CountContentTypesContext is CountContentTypes for a read that stops when
// ctx ends.
func (repo *Repository) CountContentTypesContext(ctx context.Context, sourceExclusion []string) (domain.ContentTypeCounts, error) {
	sources, err := domain.NormalizeSourceExclusion(sourceExclusion)
	if err != nil {
		return domain.ContentTypeCounts{}, err
	}
	jobs := []domain.JobName{domain.JobSitemap}
	kept := "1"
	if len(sources) > 0 {
		jobs = append(jobs, domain.JobTrafficSource)
		kept = pairSourceCondition(sources)
	}
	var rows []struct {
		ContentType string `db:"content_type"`
		Count       int    `db:"count"`
	}
	result := domain.ContentTypeCounts{Counts: []*domain.ContentTypeCount{}}
	err = repo.inReadTxContext(ctx, func(tx *sqlx.Tx) error {
		complete, err := jobCompleteness(tx, jobs...)
		if err != nil {
			return err
		}
		result.Complete = complete
		// Origins have parent 0 in sitemap_count, and their buckets hold
		// every linked pair.
		query := `SELECT content_type, sum(` + keptSitemapCount("pairs", sources) + `) AS count
			  FROM sitemap_count c
			  WHERE parent_id = 0
			  GROUP BY content_type
			  HAVING count > 0
			  ORDER BY count DESC, content_type ASC`
		if !complete[domain.JobSitemap] {
			query = `SELECT
			  COALESCE(content_type, '') AS content_type,
			  COUNT(*) AS count
			  FROM request
			  WHERE ` + kept + `
			  GROUP BY COALESCE(content_type, '')
			  ORDER BY count DESC, content_type ASC`
		}
		return tx.SelectContext(ctx, &rows, query)
	})
	if err != nil {
		return domain.ContentTypeCounts{}, fmt.Errorf("counting content types: %w", err)
	}

	for _, row := range rows {
		result.Counts = append(result.Counts, &domain.ContentTypeCount{ContentType: row.ContentType, Count: row.Count})
	}
	return result, nil
}
