package db

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// fastWriter holds cached driver.Stmt handles and direct driver.Conn execution
// helpers for the Repository's single writer connection. Running capture and
// index transactions through conn.Raw + driver.StmtContext with
// context.Background() avoids database/sql's per-Query goroutine spawn in
// Rows.initContextClose (caused by sql.Tx's cancellable tx.ctx), eliminates
// sqlx.NamedExec query compilation and struct reflection, and reuses each
// statement's C-string SQL across transactions.
type fastWriter struct {
	dc     driver.Conn
	execer driver.ExecerContext
	prep   driver.ConnPrepareContext
	stmts  map[string]driver.Stmt
}

func newFastWriter(dc driver.Conn) (*fastWriter, bool) {
	execer, ok1 := dc.(driver.ExecerContext)
	prep, ok2 := dc.(driver.ConnPrepareContext)
	if !ok1 || !ok2 {
		return nil, false
	}
	return &fastWriter{
		dc:     dc,
		execer: execer,
		prep:   prep,
		stmts:  make(map[string]driver.Stmt, 32),
	}, true
}

func (fw *fastWriter) close() {
	if fw == nil {
		return
	}
	for k, s := range fw.stmts {
		_ = s.Close()
		delete(fw.stmts, k)
	}
}

func (fw *fastWriter) stmt(ctx context.Context, query string) (driver.Stmt, error) {
	if s, ok := fw.stmts[query]; ok {
		return s, nil
	}
	s, err := fw.prep.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	fw.stmts[query] = s
	return s, nil
}

func (fw *fastWriter) execSQL(ctx context.Context, query string, args ...driver.NamedValue) (driver.Result, error) {
	return fw.execer.ExecContext(ctx, query, args)
}

func (fw *fastWriter) exec(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s, err := fw.stmt(ctx, query)
	if err != nil {
		return nil, err
	}
	return s.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (fw *fastWriter) queryRow(ctx context.Context, query string, args []driver.NamedValue, dest []driver.Value) (bool, error) {
	s, err := fw.stmt(ctx, query)
	if err != nil {
		return false, err
	}
	rows, err := s.(driver.StmtQueryContext).QueryContext(ctx, args)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if err := rows.Next(dest); err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (repo *Repository) withFastTx(fn func(fw *fastWriter, ctx context.Context) error) error {
	ctx := context.Background()
	conn, err := repo.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	return conn.Raw(func(driverConn any) error {
		dc, ok := driverConn.(driver.Conn)
		if !ok {
			return errors.New("writer driver connection does not implement driver.Conn")
		}
		repo.fastMu.Lock()
		fw := repo.fast
		if fw == nil || fw.dc != dc {
			if fw != nil {
				fw.close()
			}
			var created bool
			fw, created = newFastWriter(dc)
			if !created {
				repo.fast = nil
				repo.fastMu.Unlock()
				return errors.New("writer driver connection does not support ExecerContext/ConnPrepareContext")
			}
			repo.fast = fw
		}
		repo.fastMu.Unlock()

		if _, err := fw.execSQL(ctx, "BEGIN IMMEDIATE"); err != nil {
			return err
		}
		if err := fn(fw, ctx); err != nil {
			_, _ = fw.execSQL(ctx, "ROLLBACK")
			return err
		}
		if _, err := fw.execSQL(ctx, "COMMIT"); err != nil {
			_, _ = fw.execSQL(ctx, "ROLLBACK")
			return err
		}
		return nil
	})
}

func (repo *Repository) closeFastWriter() {
	repo.fastMu.Lock()
	hasFast := repo.fast != nil
	repo.fastMu.Unlock()
	if !hasFast || repo.writer == nil {
		return
	}
	ctx := context.Background()
	conn, err := repo.writer.Conn(ctx)
	if err != nil {
		repo.fastMu.Lock()
		if repo.fast != nil {
			repo.fast.close()
			repo.fast = nil
		}
		repo.fastMu.Unlock()
		return
	}
	defer conn.Close()
	_ = conn.Raw(func(any) error {
		repo.fastMu.Lock()
		if repo.fast != nil {
			repo.fast.close()
			repo.fast = nil
		}
		repo.fastMu.Unlock()
		return nil
	})
}

// Precomputed SQL statements for the fast capture and indexing paths.
const (
	sqlInsertRequest = `INSERT INTO request(id, scheme, method, host, path, request_raw, requested_at, metadata, length,
		client_protocol, origin_protocol)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`
	sqlInsertPairNumber      = `INSERT INTO pair_number (number, request_id) VALUES (?, ?)`
	sqlInsertHighlight       = `INSERT INTO pair_highlight (request_id, highlight) VALUES (?, ?) ON CONFLICT (request_id) DO UPDATE SET highlight = excluded.highlight`
	sqlDeleteHighlight       = `DELETE FROM pair_highlight WHERE request_id = ?`
	sqlSyncInterceptedInsert = `INSERT OR IGNORE INTO pair_intercepted (request_id) SELECT id FROM request WHERE id = ? AND ` + isIntercepted
	sqlSyncInterceptedDelete = `DELETE FROM pair_intercepted WHERE request_id = ? AND NOT EXISTS (SELECT 1 FROM request WHERE id = ? AND ` + isIntercepted + `)`
	sqlInsertPairSource      = `INSERT OR IGNORE INTO pair_source (request_id, source) VALUES (?, ?)`
	sqlSelectSitemapNodeName = `SELECT id FROM sitemap_node WHERE name = ?`
	sqlSelectSitemapParent   = `SELECT coalesce(parent_id, 0) FROM sitemap_node WHERE id = ?`
	sqlInsertSitemapNode     = `INSERT INTO sitemap_node (parent_id, name, depth) VALUES (nullif(?, 0), ?, ?) RETURNING id`
	sqlInsertPairSitemap     = `INSERT INTO pair_sitemap (request_id, node_id) VALUES (?, ?)`
	sqlUpsertSitemapCount    = `INSERT INTO sitemap_count (parent_id, node_id, content_type, pairs, errors)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (parent_id, node_id, content_type) DO UPDATE SET
			pairs = pairs + excluded.pairs, errors = errors + excluded.errors`
	sqlDeleteSitemapCountZero = `DELETE FROM sitemap_count
		WHERE parent_id = ? AND node_id = ? AND content_type = ? AND pairs <= 0`
	sqlUpsertSitemapSourceCount = `INSERT INTO sitemap_source_count (parent_id, node_id, content_type, source, pairs, errors)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (parent_id, node_id, content_type, source) DO UPDATE SET
			pairs = pairs + excluded.pairs, errors = errors + excluded.errors`
	sqlDeleteSitemapSourceCountZero = `DELETE FROM sitemap_source_count
		WHERE parent_id = ? AND node_id = ? AND content_type = ? AND source = ? AND pairs <= 0`
	sqlSelectStatusCodeScan = `SELECT j.complete, s.started, s.status_code, s.request_id
		FROM background_job j
		JOIN status_code_count_scan s ON s.id = 1
		WHERE j.name = ?`
	sqlUpsertStatusCodeCount = `INSERT INTO status_code_count (status_code, pairs) VALUES (?, ?)
		ON CONFLICT (status_code) DO UPDATE SET pairs = pairs + excluded.pairs`
	sqlQueueTrafficIndex  = `INSERT INTO traffic_index_pending (request_id) VALUES (?) ON CONFLICT DO NOTHING`
	sqlSelectSitemapState = `SELECT ps.node_id, r.content_type, r.status_code, coalesce(s.source, '') AS source
		FROM request r LEFT JOIN pair_sitemap ps ON ps.request_id = r.id
		LEFT JOIN pair_source s ON s.request_id = r.id WHERE r.id = ?`
	sqlUpdateResponse = `UPDATE request SET
		status = ?,
		status_code = ?,
		response_raw = ?,
		content_type = ?,
		length = ?,
		responded_at = ?,
		upstream_proxy_name = ?,
		upstream_proxy_address = ?,
		origin_protocol = coalesce(?, origin_protocol),
		grpc_status = ?,
		metadata = json_patch(coalesce(metadata, '{}'), ?)
		WHERE id = ?`
	sqlInsertResponseOrder = `INSERT INTO pair_response_order (request_id) VALUES (?)`
	sqlRequeueStreamMsgs   = `INSERT OR IGNORE INTO message_index_pending (kind, message_id)
		SELECT ?, id FROM stream_messages WHERE request_id = ? AND direction = ?`
	sqlInsertWSMessage = `INSERT INTO websocket_messages(
		id, connection_id, direction, opcode, frame_count, compressed, payload, is_binary, created_at, metadata
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	sqlInsertStreamMessage = `INSERT INTO stream_messages(` + streamMessageColumns + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	sqlQueueMessageIndex   = `INSERT INTO message_index_pending (kind, message_id) VALUES (?, ?) ON CONFLICT DO NOTHING`
	sqlRecordStreamedPair  = `UPDATE request SET
		request_framing = coalesce(?, request_framing),
		response_framing = coalesce(?, response_framing),
		request_stream_ending = coalesce(?, request_stream_ending),
		response_stream_ending = coalesce(?, response_stream_ending)
		WHERE id = ?`
	sqlInsertTrafficIndexKey = `INSERT INTO traffic_index_key (request_id, request_body_cut, response_body_cut)
		VALUES (?, ?, ?) ON CONFLICT (request_id) DO NOTHING`
	sqlSelectTrafficIndexKey = `SELECT id FROM traffic_index_key WHERE request_id = ?`
	sqlUpdateTrafficBodyCut  = `UPDATE traffic_index_key SET request_body_cut = ?, response_body_cut = ? WHERE id = ?`
	sqlWriteTrafficIndex     = `INSERT OR REPLACE INTO traffic_index
		(rowid, request_head, request_body, response_head, response_body, note, metadata)
		VALUES (?, ?, ?, ?, ?, NULL, NULL)`
	sqlWriteAnnotationIndex   = `INSERT OR REPLACE INTO traffic_annotation_index (rowid, note, metadata) VALUES (?, ?, ?)`
	sqlDeleteTrafficPending   = `DELETE FROM traffic_index_pending WHERE request_id = ?`
	sqlDeleteMessagePending   = `DELETE FROM message_index_pending WHERE kind = ? AND message_id = ?`
	sqlInsertMessageIndexKey  = `INSERT INTO message_index_key (kind, message_id, request_id, connection_id) VALUES (?, ?, ?, ?) ON CONFLICT (message_id) DO NOTHING`
	sqlSelectMessageIndexKey  = `SELECT id FROM message_index_key WHERE message_id = ?`
	sqlWriteMessageIndex      = `INSERT OR REPLACE INTO message_index (rowid, payload, metadata) VALUES (?, ?, ?)`
	sqlCheckStreamHasResponse = `SELECT coalesce(content_type, '') != '' OR coalesce(octet_length(response_raw), 0) > 0 FROM request WHERE id = ?`
)

// encodeMetadataValue converts a metadata map to a SQLite driver.Value,
// stripping derived keys without allocating when the map is empty.
func encodeMetadataValue(meta map[string]any) (driver.Value, error) {
	if len(meta) == 0 {
		return "{}", nil
	}
	clean := withoutManagedMetadata(meta)
	if len(clean) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func encodeRawMetadataValue(meta map[string]any) (driver.Value, error) {
	if len(meta) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func nv(ordinal int, val driver.Value) driver.NamedValue {
	return driver.NamedValue{Ordinal: ordinal, Value: val}
}

func nullStringValue(s string) driver.Value {
	if s == "" {
		return nil
	}
	return s
}

func asInt64(v driver.Value) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case bool:
		if x {
			return 1
		}
		return 0
	default:
		return 0
	}
}

func asNullInt64(v driver.Value) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: asInt64(v), Valid: true}
}

func asString(v driver.Value) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return ""
	}
}

func asNullString(v driver.Value) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: asString(v), Valid: true}
}

func asBytes(v driver.Value) []byte {
	switch x := v.(type) {
	case []byte:
		return x
	case string:
		return []byte(x)
	default:
		return nil
	}
}

func (fw *fastWriter) advancePairHighWater(ctx context.Context, idStr string) error {
	if len(pairJobNames) == 0 {
		return nil
	}
	args := make([]driver.NamedValue, 2+len(pairJobNames))
	args[0] = nv(1, idStr)
	args[1] = nv(2, idStr)
	for i, name := range pairJobNames {
		args[2+i] = nv(3+i, string(name))
	}
	if _, err := fw.exec(ctx, pairHighWaterSQL, args); err != nil {
		return fmt.Errorf("advancing the background job high-water mark: %w", err)
	}
	return nil
}

func (fw *fastWriter) advanceMessageHighWater(ctx context.Context, idStr string) error {
	if len(messageJobNames) == 0 {
		return nil
	}
	args := make([]driver.NamedValue, 2+len(messageJobNames))
	args[0] = nv(1, idStr)
	args[1] = nv(2, idStr)
	for i, name := range messageJobNames {
		args[2+i] = nv(3+i, string(name))
	}
	if _, err := fw.exec(ctx, messageHighWaterSQL, args); err != nil {
		return fmt.Errorf("advancing the background job high-water mark: %w", err)
	}
	return nil
}

func (fw *fastWriter) loadStatusCodeScan(ctx context.Context) (statusCodeScanState, error) {
	var args [1]driver.NamedValue
	args[0] = nv(1, string(domain.JobStatusCodeCount))
	var dest [4]driver.Value
	ok, err := fw.queryRow(ctx, sqlSelectStatusCodeScan, args[:], dest[:])
	if err != nil {
		return statusCodeScanState{}, fmt.Errorf("reading status_code_count scan state: %w", err)
	}
	if !ok {
		return statusCodeScanState{}, nil
	}
	return statusCodeScanState{
		Complete:   asInt64(dest[0]) != 0,
		Started:    asInt64(dest[1]) != 0,
		StatusCode: asNullInt64(dest[2]),
		RequestID:  asNullString(dest[3]),
	}, nil
}

func (fw *fastWriter) addStatusCodeDelta(ctx context.Context, code int64, delta int) error {
	if delta == 0 {
		return nil
	}
	var args [2]driver.NamedValue
	args[0] = nv(1, code)
	args[1] = nv(2, int64(delta))
	if _, err := fw.exec(ctx, sqlUpsertStatusCodeCount, args[:]); err != nil {
		return fmt.Errorf("updating status_code_count for %d: %w", code, err)
	}
	return nil
}

func (fw *fastWriter) applyCaptureHighlight(ctx context.Context, idStr string, highlight *int) error {
	if highlight == nil {
		var args [1]driver.NamedValue
		args[0] = nv(1, idStr)
		if _, err := fw.exec(ctx, sqlDeleteHighlight, args[:]); err != nil {
			return fmt.Errorf("clearing capture highlight for %s: %w", idStr, err)
		}
		return nil
	}
	if *highlight < domain.MinHighlight || *highlight > domain.MaxHighlight {
		return fmt.Errorf("%w: %d is not from %d to %d", domain.ErrInvalidHighlight, *highlight, domain.MinHighlight, domain.MaxHighlight)
	}
	var args [2]driver.NamedValue
	args[0] = nv(1, idStr)
	args[1] = nv(2, int64(*highlight))
	if _, err := fw.exec(ctx, sqlInsertHighlight, args[:]); err != nil {
		return fmt.Errorf("setting capture highlight for %s: %w", idStr, err)
	}
	return nil
}

func (fw *fastWriter) syncIntercepted(ctx context.Context, idStr string) error {
	var args1 [1]driver.NamedValue
	args1[0] = nv(1, idStr)
	if _, err := fw.exec(ctx, sqlSyncInterceptedInsert, args1[:]); err != nil {
		return fmt.Errorf("counting intercepted pair %s: %w", idStr, err)
	}
	var args2 [2]driver.NamedValue
	args2[0] = nv(1, idStr)
	args2[1] = nv(2, idStr)
	if _, err := fw.exec(ctx, sqlSyncInterceptedDelete, args2[:]); err != nil {
		return fmt.Errorf("uncounting intercepted pair %s: %w", idStr, err)
	}
	return nil
}

func (fw *fastWriter) sitemapAncestry(ctx context.Context, node int64, byID map[int64][]sitemapEdge) ([]sitemapEdge, error) {
	if node == 0 {
		return nil, nil
	}
	if byID != nil {
		if cached, ok := byID[node]; ok {
			return cached, nil
		}
	}
	var chain []sitemapEdge
	cur := node
	var args [1]driver.NamedValue
	var dest [1]driver.Value
	for cur != 0 {
		if byID != nil {
			if cached, ok := byID[cur]; ok {
				chain = append(chain, cached...)
				break
			}
		}
		args[0] = nv(1, cur)
		ok, err := fw.queryRow(ctx, sqlSelectSitemapParent, args[:], dest[:])
		if err != nil {
			return nil, fmt.Errorf("reading sitemap node %d: %w", cur, err)
		}
		if !ok {
			return nil, fmt.Errorf("reading sitemap node %d: %w", cur, sql.ErrNoRows)
		}
		parent := asInt64(dest[0])
		chain = append(chain, sitemapEdge{parent: parent, node: cur})
		cur = parent
	}
	if byID != nil {
		for i := range chain {
			byID[chain[i].node] = chain[i:]
		}
	}
	return chain, nil
}

func (fw *fastWriter) sitemapNodes(ctx context.Context, nodes []domain.SitemapNode, byName map[string][]sitemapEdge, byID map[int64][]sitemapEdge) ([]sitemapEdge, error) {
	leafName := nodes[len(nodes)-1].Name
	if byName != nil {
		if cached, ok := byName[leafName]; ok {
			return cached, nil
		}
	}
	var existing int64
	missing := len(nodes)
	var args1 [1]driver.NamedValue
	var dest1 [1]driver.Value
	for missing > 0 {
		name := nodes[missing-1].Name
		if byName != nil {
			if cached, ok := byName[name]; ok {
				existing = cached[0].node
				break
			}
		}
		args1[0] = nv(1, name)
		ok, err := fw.queryRow(ctx, sqlSelectSitemapNodeName, args1[:], dest1[:])
		if err != nil {
			return nil, err
		}
		if ok {
			existing = asInt64(dest1[0])
			break
		}
		missing--
	}
	var chain []sitemapEdge
	if existing != 0 {
		var err error
		chain, err = fw.sitemapAncestry(ctx, existing, byID)
		if err != nil {
			return nil, err
		}
	}
	if missing == len(nodes) {
		if byName != nil {
			byName[leafName] = chain
		}
		return chain, nil
	}
	// Prepend newly inserted nodes cleanly without repeated reallocations.
	toInsert := len(nodes) - missing
	full := make([]sitemapEdge, toInsert+len(chain))
	copy(full[toInsert:], chain)
	parent := existing
	var insArgs [3]driver.NamedValue
	for depth := missing; depth < len(nodes); depth++ {
		insArgs[0] = nv(1, parent)
		insArgs[1] = nv(2, nodes[depth].Name)
		insArgs[2] = nv(3, int64(depth))
		ok, err := fw.queryRow(ctx, sqlInsertSitemapNode, insArgs[:], dest1[:])
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, sql.ErrNoRows
		}
		id := asInt64(dest1[0])
		idx := toInsert - 1 - (depth - missing)
		full[idx] = sitemapEdge{parent: parent, node: id}
		if byName != nil {
			byName[nodes[depth].Name] = full[idx:]
		}
		if byID != nil {
			byID[id] = full[idx:]
		}
		parent = id
	}
	return full, nil
}

func (fw *fastWriter) applySitemapCountDelta(ctx context.Context, parent, node int64, contentType string, delta, errorDelta int) error {
	if delta == 0 && errorDelta == 0 {
		return nil
	}
	var args [5]driver.NamedValue
	args[0] = nv(1, parent)
	args[1] = nv(2, node)
	args[2] = nv(3, contentType)
	args[3] = nv(4, int64(delta))
	args[4] = nv(5, int64(errorDelta))
	if _, err := fw.exec(ctx, sqlUpsertSitemapCount, args[:]); err != nil {
		return fmt.Errorf("counting in the sitemap: %w", err)
	}
	if delta < 0 {
		var delArgs [3]driver.NamedValue
		delArgs[0] = nv(1, parent)
		delArgs[1] = nv(2, node)
		delArgs[2] = nv(3, contentType)
		if _, err := fw.exec(ctx, sqlDeleteSitemapCountZero, delArgs[:]); err != nil {
			return fmt.Errorf("counting in the sitemap: %w", err)
		}
	}
	return nil
}

func (fw *fastWriter) applySitemapSourceCountDelta(ctx context.Context, parent, node int64, contentType string, source domain.TrafficSource, delta, errorDelta int) error {
	if source == domain.SourceCaptured || (delta == 0 && errorDelta == 0) {
		return nil
	}
	var args [6]driver.NamedValue
	args[0] = nv(1, parent)
	args[1] = nv(2, node)
	args[2] = nv(3, contentType)
	args[3] = nv(4, string(source))
	args[4] = nv(5, int64(delta))
	args[5] = nv(6, int64(errorDelta))
	if _, err := fw.exec(ctx, sqlUpsertSitemapSourceCount, args[:]); err != nil {
		return fmt.Errorf("counting a source in the sitemap: %w", err)
	}
	if delta < 0 {
		var delArgs [4]driver.NamedValue
		delArgs[0] = nv(1, parent)
		delArgs[1] = nv(2, node)
		delArgs[2] = nv(3, contentType)
		delArgs[3] = nv(4, string(source))
		if _, err := fw.exec(ctx, sqlDeleteSitemapSourceCountZero, delArgs[:]); err != nil {
			return fmt.Errorf("counting a source in the sitemap: %w", err)
		}
	}
	return nil
}

func (fw *fastWriter) countInSitemap(ctx context.Context, chain []sitemapEdge, bucket sitemapBucket, delta int) error {
	errorDelta := 0
	if bucket.isError {
		errorDelta = delta
	}
	if bucket.source != domain.SourceCaptured {
		for _, edge := range chain {
			if err := fw.applySitemapSourceCountDelta(ctx, edge.parent, edge.node, bucket.contentType, bucket.source, delta, errorDelta); err != nil {
				return err
			}
		}
	}
	for _, edge := range chain {
		if err := fw.applySitemapCountDelta(ctx, edge.parent, edge.node, bucket.contentType, delta, errorDelta); err != nil {
			return err
		}
	}
	return nil
}

func (fw *fastWriter) selectSitemapState(ctx context.Context, idStr string) (sql.NullInt64, sitemapBucket, sql.NullInt64, error) {
	var args [1]driver.NamedValue
	args[0] = nv(1, idStr)
	var dest [4]driver.Value
	ok, err := fw.queryRow(ctx, sqlSelectSitemapState, args[:], dest[:])
	if err != nil {
		return sql.NullInt64{}, sitemapBucket{}, sql.NullInt64{}, err
	}
	if !ok {
		return sql.NullInt64{}, sitemapBucket{}, sql.NullInt64{}, nil
	}
	node := asNullInt64(dest[0])
	contentType := asNullString(dest[1])
	statusCode := asNullInt64(dest[2])
	source := domain.TrafficSource(asString(dest[3]))
	return node, bucketOf(contentType, statusCode, source), statusCode, nil
}

// insertRequestFast writes one ProxyRequest using the cached driver.Stmt fast path.
func (repo *Repository) insertRequestFast(req *domain.ProxyRequest) error {
	if req.Number == 0 {
		req.Number = repo.NextPairNumber()
	}
	idStr := req.ID.String()
	metaVal, err := encodeMetadataValue(req.Metadata)
	if err != nil {
		return fmt.Errorf("inserting request %s: %w", req.ID, err)
	}
	clientProto := cmp.Or(req.ClientProtocol, domain.ProtocolHTTP1)
	originProto := cmp.Or(req.OriginProtocol, req.ClientProtocol, domain.ProtocolHTTP1)
	nodes := domain.SitemapPath(req.Scheme, req.Host, req.Path)

	err = repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		var reqArgs [10]driver.NamedValue
		reqArgs[0] = nv(1, idStr)
		reqArgs[1] = nv(2, req.Scheme)
		reqArgs[2] = nv(3, req.Method)
		reqArgs[3] = nv(4, req.Host)
		reqArgs[4] = nv(5, req.Path)
		reqArgs[5] = nv(6, []byte(req.Raw))
		reqArgs[6] = nv(7, req.RequestedAt)
		reqArgs[7] = nv(8, metaVal)
		reqArgs[8] = nv(9, clientProto)
		reqArgs[9] = nv(10, originProto)
		if _, err := fw.exec(ctx, sqlInsertRequest, reqArgs[:]); err != nil {
			return err
		}

		var numArgs [2]driver.NamedValue
		numArgs[0] = nv(1, req.Number)
		numArgs[1] = nv(2, idStr)
		if _, err := fw.exec(ctx, sqlInsertPairNumber, numArgs[:]); err != nil {
			return fmt.Errorf("storing pair number %d: %w", req.Number, err)
		}

		if req.HighlightSet || req.Highlight != nil {
			if err := fw.applyCaptureHighlight(ctx, idStr, req.Highlight); err != nil {
				return err
			}
		}
		if _, ok := req.Metadata[interceptedKey]; ok {
			if err := fw.syncIntercepted(ctx, idStr); err != nil {
				return err
			}
		}
		if err := fw.advancePairHighWater(ctx, idStr); err != nil {
			return err
		}
		if req.Source != domain.SourceCaptured {
			var srcArgs [2]driver.NamedValue
			srcArgs[0] = nv(1, idStr)
			srcArgs[1] = nv(2, string(req.Source))
			if _, err := fw.exec(ctx, sqlInsertPairSource, srcArgs[:]); err != nil {
				return fmt.Errorf("recording the source of pair %s: %w", req.ID, err)
			}
		}

		chain, err := fw.sitemapNodes(ctx, nodes, nil, nil)
		if err != nil {
			return fmt.Errorf("adding pair %s to the sitemap: %w", req.ID, err)
		}
		var psArgs [2]driver.NamedValue
		psArgs[0] = nv(1, idStr)
		psArgs[1] = nv(2, chain[0].node)
		if _, err := fw.exec(ctx, sqlInsertPairSitemap, psArgs[:]); err != nil {
			return fmt.Errorf("linking pair %s to the sitemap: %w", req.ID, err)
		}
		if err := fw.countInSitemap(ctx, chain, sitemapBucket{source: req.Source}, 1); err != nil {
			return err
		}

		scan, err := fw.loadStatusCodeScan(ctx)
		if err != nil {
			return err
		}
		if scan.containsStr(sql.NullInt64{Int64: -1, Valid: true}, idStr) {
			if err := fw.addStatusCodeDelta(ctx, -1, 1); err != nil {
				return err
			}
		}

		var idxArgs [1]driver.NamedValue
		idxArgs[0] = nv(1, idStr)
		if _, err := fw.exec(ctx, sqlQueueTrafficIndex, idxArgs[:]); err != nil {
			return fmt.Errorf("queueing pair %s for the index: %w", req.ID, err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("inserting request %s: %w", req.ID, err)
	}
	repo.indexQueued()
	repo.pairCaptured()
	return nil
}

// insertResponseFast writes one ProxyResponse using the cached driver.Stmt fast path.
func (repo *Repository) insertResponseFast(resp *domain.ProxyResponse) error {
	idStr := resp.ID.String()
	metaVal, err := encodeMetadataValue(resp.Metadata)
	if err != nil {
		return fmt.Errorf("inserting response %s: %w", resp.ID, err)
	}
	var statusCodeArg driver.Value
	var statusCodeNull sql.NullInt64
	if resp.StatusCode > 0 {
		statusCodeArg = int64(resp.StatusCode)
		statusCodeNull = sql.NullInt64{Int64: int64(resp.StatusCode), Valid: true}
	}
	var respondedAtArg driver.Value
	if !resp.RespondedAt.IsZero() {
		respondedAtArg = resp.RespondedAt
	}
	var routeNameArg, routeAddrArg driver.Value
	if resp.Route != nil {
		routeNameArg = resp.Route.Name
		routeAddrArg = resp.Route.Address
	}
	var grpcStatusArg driver.Value
	if resp.GRPCStatus != nil {
		grpcStatusArg = int64(*resp.GRPCStatus)
	}

	var requeuedMessages bool
	err = repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		node, before, beforeStatus, err := fw.selectSitemapState(ctx, idStr)
		if err != nil {
			return err
		}

		var args [12]driver.NamedValue
		args[0] = nv(1, nullStringValue(resp.Status))
		args[1] = nv(2, statusCodeArg)
		args[2] = nv(3, []byte(resp.Raw))
		args[3] = nv(4, nullStringValue(resp.ContentType))
		args[4] = nv(5, cmp.Or(resp.Length, "0"))
		args[5] = nv(6, respondedAtArg)
		args[6] = nv(7, routeNameArg)
		args[7] = nv(8, routeAddrArg)
		args[8] = nv(9, nullStringValue(resp.OriginProtocol))
		args[9] = nv(10, grpcStatusArg)
		args[10] = nv(11, metaVal)
		args[11] = nv(12, idStr)
		res, err := fw.exec(ctx, sqlUpdateResponse, args[:])
		if err != nil {
			return err
		}
		if err := changedRow(res, domain.ErrPairNotFound); err != nil {
			return err
		}

		scan, err := fw.loadStatusCodeScan(ctx)
		if err != nil {
			return err
		}
		beforeIn := scan.containsStr(beforeStatus, idStr)
		afterIn := scan.containsStr(statusCodeNull, idStr)
		beforeKey := canonicalStatusCode(beforeStatus)
		afterKey := canonicalStatusCode(statusCodeNull)
		if !(beforeIn && afterIn && beforeKey == afterKey) {
			if beforeIn {
				if err := fw.addStatusCodeDelta(ctx, beforeKey, -1); err != nil {
					return err
				}
			}
			if afterIn {
				if err := fw.addStatusCodeDelta(ctx, afterKey, 1); err != nil {
					return err
				}
			}
		}

		var orderArgs [1]driver.NamedValue
		orderArgs[0] = nv(1, idStr)
		if _, err := fw.exec(ctx, sqlInsertResponseOrder, orderArgs[:]); err != nil {
			return fmt.Errorf("recording the response order: %w", err)
		}
		if _, ok := resp.Metadata[interceptedKey]; ok {
			if err := fw.syncIntercepted(ctx, idStr); err != nil {
				return err
			}
		}
		if resp.HighlightSet || resp.Highlight != nil {
			if err := fw.applyCaptureHighlight(ctx, idStr, resp.Highlight); err != nil {
				return err
			}
		}
		if node.Valid {
			after := bucketOf(sql.NullString{String: resp.ContentType, Valid: resp.ContentType != ""}, statusCodeNull, before.source)
			if before != after {
				chain, err := fw.sitemapAncestry(ctx, node.Int64, nil)
				if err != nil {
					return err
				}
				if err := fw.countInSitemap(ctx, chain, after, 1); err != nil {
					return err
				}
				if err := fw.countInSitemap(ctx, chain, before, -1); err != nil {
					return err
				}
			}
		}
		if _, err := fw.exec(ctx, sqlQueueTrafficIndex, orderArgs[:]); err != nil {
			return fmt.Errorf("queueing pair %s for the index: %w", resp.ID, err)
		}

		var rqArgs [3]driver.NamedValue
		rqArgs[0] = nv(1, string(messageKindStream))
		rqArgs[1] = nv(2, idStr)
		rqArgs[2] = nv(3, domain.StreamDirectionResponse)
		requeueRes, err := fw.exec(ctx, sqlRequeueStreamMsgs, rqArgs[:])
		if err != nil {
			return fmt.Errorf("re-queueing response stream messages for pair %s: %w", resp.ID, err)
		}
		requeued, err := requeueRes.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting re-queued stream messages for pair %s: %w", resp.ID, err)
		}
		requeuedMessages = requeued > 0
		return nil
	})
	if err != nil {
		return fmt.Errorf("inserting response %s: %w", resp.ID, err)
	}
	repo.indexQueued()
	if requeuedMessages {
		repo.messageIndexQueued()
	}
	return nil
}

// insertWebSocketMessageFast writes one WebSocketMessage using the fast path.
func (repo *Repository) insertWebSocketMessageFast(msg *domain.WebSocketMessage) error {
	idStr := msg.ID.String()
	connStr := msg.ConnectionID.String()
	metaVal, err := encodeRawMetadataValue(msg.Metadata)
	if err != nil {
		return fmt.Errorf("inserting websocket message %s: %w", msg.ID, err)
	}
	var isBinary int64
	if msg.IsBinary {
		isBinary = 1
	}
	err = repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		var args [10]driver.NamedValue
		args[0] = nv(1, idStr)
		args[1] = nv(2, connStr)
		args[2] = nv(3, msg.Direction)
		args[3] = nv(4, int64(msg.Opcode))
		args[4] = nv(5, int64(msg.FrameCount))
		args[5] = nv(6, msg.Compressed)
		args[6] = nv(7, msg.Payload)
		args[7] = nv(8, isBinary)
		args[8] = nv(9, msg.CreatedAt)
		args[9] = nv(10, metaVal)
		if _, err := fw.exec(ctx, sqlInsertWSMessage, args[:]); err != nil {
			return fmt.Errorf("inserting websocket message %s: %w", msg.ID, err)
		}
		var qArgs [2]driver.NamedValue
		qArgs[0] = nv(1, string(messageKindWebSocket))
		qArgs[1] = nv(2, idStr)
		if _, err := fw.exec(ctx, sqlQueueMessageIndex, qArgs[:]); err != nil {
			return fmt.Errorf("queueing %s message %s for the index: %w", messageKindWebSocket, msg.ID, err)
		}
		return fw.advanceMessageHighWater(ctx, idStr)
	})
	if err != nil {
		return err
	}
	repo.messageIndexQueued()
	return nil
}

// insertStreamMessageFast writes one StreamMessage using the fast path.
func (repo *Repository) insertStreamMessageFast(message *domain.StreamMessage) error {
	idStr := message.ID.String()
	pairStr := message.PairID.String()
	metaVal, err := encodeRawMetadataValue(message.Metadata)
	if err != nil {
		return fmt.Errorf("inserting stream message %s: %w", message.ID, err)
	}
	payload := message.Payload
	if payload == nil {
		payload = []byte{}
	}
	var flagsArg driver.Value
	if message.Flags != nil {
		flagsArg = int64(*message.Flags)
	}
	err = repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		var args [9]driver.NamedValue
		args[0] = nv(1, idStr)
		args[1] = nv(2, pairStr)
		args[2] = nv(3, message.Direction)
		args[3] = nv(4, message.Framing)
		args[4] = nv(5, flagsArg)
		args[5] = nv(6, payload)
		args[6] = nv(7, message.Compressed)
		args[7] = nv(8, message.CreatedAt)
		args[8] = nv(9, metaVal)
		if _, err := fw.exec(ctx, sqlInsertStreamMessage, args[:]); err != nil {
			return fmt.Errorf("inserting stream message %s: %w", message.ID, err)
		}
		var qArgs [2]driver.NamedValue
		qArgs[0] = nv(1, string(messageKindStream))
		qArgs[1] = nv(2, idStr)
		if _, err := fw.exec(ctx, sqlQueueMessageIndex, qArgs[:]); err != nil {
			return fmt.Errorf("queueing %s message %s for the index: %w", messageKindStream, message.ID, err)
		}
		return fw.advanceMessageHighWater(ctx, idStr)
	})
	if err != nil {
		return err
	}
	repo.messageIndexQueued()
	return nil
}

// WriteCaptureBatch writes a FIFO slice of captured items (*domain.ProxyRequest,
// *domain.ProxyResponse, *domain.WebSocketMessage, *domain.StreamMessage,
// *domain.StreamedPairRecord) in a single SQLite transaction, coalescing
// sitemap count deltas, status_code_count deltas, high-water updates, and
// index-queue rows across the batch.
//
// Responses whose pair was deleted while in flight (domain.ErrPairNotFound) are
// recorded in droppedResponses rather than aborting the batch. Any other error
// rolls back the transaction so the caller can fall back to writing items one
// by one and isolate the failing item.
func (repo *Repository) WriteCaptureBatch(items []any) (droppedResponses []uuid.UUID, err error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) == 1 {
		switch item := items[0].(type) {
		case *domain.ProxyRequest:
			return nil, repo.InsertRequest(item)
		case *domain.ProxyResponse:
			err := repo.InsertResponse(item)
			if errors.Is(err, domain.ErrPairNotFound) {
				return []uuid.UUID{item.ID}, nil
			}
			return nil, err
		case *domain.WebSocketMessage:
			return nil, repo.InsertMessage(item)
		case *domain.StreamMessage:
			return nil, repo.InsertStreamMessage(item)
		case *domain.StreamedPairRecord:
			return nil, repo.RecordStreamedPair(item)
		}
	}

	type sitemapDeltaKey struct {
		parent      int64
		node        int64
		contentType string
	}
	type sitemapSourceDeltaKey struct {
		parent      int64
		node        int64
		contentType string
		source      domain.TrafficSource
	}
	type deltaPair struct {
		pairs  int
		errors int
	}
	type batchPairState struct {
		nodeID     int64
		bucket     sitemapBucket
		statusCode sql.NullInt64
	}

	// Pre-assign pair numbers and precompute metadata/sitemap paths before
	// acquiring the SQLite writer lock.
	type preparedReq struct {
		idStr   string
		metaVal driver.Value
		nodes   []domain.SitemapNode
	}
	type preparedResp struct {
		idStr   string
		metaVal driver.Value
	}
	type preparedMsg struct {
		idStr   string
		metaVal driver.Value
	}

	reqPreps := make(map[int]preparedReq)
	respPreps := make(map[int]preparedResp)
	msgPreps := make(map[int]preparedMsg)
	for i, raw := range items {
		switch item := raw.(type) {
		case *domain.ProxyRequest:
			if item.Number == 0 {
				item.Number = repo.NextPairNumber()
			}
			metaVal, err := encodeMetadataValue(item.Metadata)
			if err != nil {
				return nil, fmt.Errorf("inserting request %s: %w", item.ID, err)
			}
			reqPreps[i] = preparedReq{
				idStr:   item.ID.String(),
				metaVal: metaVal,
				nodes:   domain.SitemapPath(item.Scheme, item.Host, item.Path),
			}
		case *domain.ProxyResponse:
			metaVal, err := encodeMetadataValue(item.Metadata)
			if err != nil {
				return nil, fmt.Errorf("inserting response %s: %w", item.ID, err)
			}
			respPreps[i] = preparedResp{
				idStr:   item.ID.String(),
				metaVal: metaVal,
			}
		case *domain.WebSocketMessage:
			metaVal, err := encodeRawMetadataValue(item.Metadata)
			if err != nil {
				return nil, fmt.Errorf("inserting websocket message %s: %w", item.ID, err)
			}
			msgPreps[i] = preparedMsg{idStr: item.ID.String(), metaVal: metaVal}
		case *domain.StreamMessage:
			metaVal, err := encodeRawMetadataValue(item.Metadata)
			if err != nil {
				return nil, fmt.Errorf("inserting stream message %s: %w", item.ID, err)
			}
			msgPreps[i] = preparedMsg{idStr: item.ID.String(), metaVal: metaVal}
		}
	}

	var (
		capturedPairs    int
		queuedTraffic    bool
		queuedMessages   bool
		maxPairID        string
		maxMsgID         string
		localDroppedResp []uuid.UUID
	)

	err = repo.withFastTx(func(fw *fastWriter, ctx context.Context) error {
		localDroppedResp = nil
		capturedPairs = 0
		queuedTraffic = false
		queuedMessages = false
		maxPairID = ""
		maxMsgID = ""

		var (
			scanLoaded        bool
			scan              statusCodeScanState
			statusDeltas      map[int64]int
			sitemapByName     map[string][]sitemapEdge
			sitemapByID       map[int64][]sitemapEdge
			sitemapDeltas     map[sitemapDeltaKey]deltaPair
			sitemapSrcDeltas  map[sitemapSourceDeltaKey]deltaPair
			inBatchPairs      map[string]batchPairState
			trafficPendingIDs []string
			trafficPendingSet map[string]struct{}
			msgPending        []pendingMessagePair
		)

		ensureScan := func() error {
			if scanLoaded {
				return nil
			}
			var err error
			scan, err = fw.loadStatusCodeScan(ctx)
			if err != nil {
				return err
			}
			scanLoaded = true
			return nil
		}
		addStatus := func(code int64, delta int) {
			if delta == 0 {
				return
			}
			if statusDeltas == nil {
				statusDeltas = make(map[int64]int, 8)
			}
			statusDeltas[code] += delta
		}
		addSitemap := func(chain []sitemapEdge, bucket sitemapBucket, delta int) {
			if delta == 0 {
				return
			}
			errorDelta := 0
			if bucket.isError {
				errorDelta = delta
			}
			if sitemapDeltas == nil {
				sitemapDeltas = make(map[sitemapDeltaKey]deltaPair, 16)
			}
			for _, edge := range chain {
				k := sitemapDeltaKey{parent: edge.parent, node: edge.node, contentType: bucket.contentType}
				d := sitemapDeltas[k]
				d.pairs += delta
				d.errors += errorDelta
				sitemapDeltas[k] = d
			}
			if bucket.source != domain.SourceCaptured {
				if sitemapSrcDeltas == nil {
					sitemapSrcDeltas = make(map[sitemapSourceDeltaKey]deltaPair, 8)
				}
				for _, edge := range chain {
					k := sitemapSourceDeltaKey{parent: edge.parent, node: edge.node, contentType: bucket.contentType, source: bucket.source}
					d := sitemapSrcDeltas[k]
					d.pairs += delta
					d.errors += errorDelta
					sitemapSrcDeltas[k] = d
				}
			}
		}
		queueTraffic := func(idStr string) {
			if trafficPendingSet == nil {
				trafficPendingSet = make(map[string]struct{}, 32)
			}
			if _, exists := trafficPendingSet[idStr]; !exists {
				trafficPendingSet[idStr] = struct{}{}
				trafficPendingIDs = append(trafficPendingIDs, idStr)
			}
		}

		for i, raw := range items {
			switch item := raw.(type) {
			case *domain.ProxyRequest:
				prep := reqPreps[i]
				idStr := prep.idStr
				clientProto := cmp.Or(item.ClientProtocol, domain.ProtocolHTTP1)
				originProto := cmp.Or(item.OriginProtocol, item.ClientProtocol, domain.ProtocolHTTP1)

				var reqArgs [10]driver.NamedValue
				reqArgs[0] = nv(1, idStr)
				reqArgs[1] = nv(2, item.Scheme)
				reqArgs[2] = nv(3, item.Method)
				reqArgs[3] = nv(4, item.Host)
				reqArgs[4] = nv(5, item.Path)
				reqArgs[5] = nv(6, []byte(item.Raw))
				reqArgs[6] = nv(7, item.RequestedAt)
				reqArgs[7] = nv(8, prep.metaVal)
				reqArgs[8] = nv(9, clientProto)
				reqArgs[9] = nv(10, originProto)
				if _, err := fw.exec(ctx, sqlInsertRequest, reqArgs[:]); err != nil {
					return fmt.Errorf("inserting request %s: %w", item.ID, err)
				}

				var numArgs [2]driver.NamedValue
				numArgs[0] = nv(1, item.Number)
				numArgs[1] = nv(2, idStr)
				if _, err := fw.exec(ctx, sqlInsertPairNumber, numArgs[:]); err != nil {
					return fmt.Errorf("storing pair number %d: %w", item.Number, err)
				}

				if item.HighlightSet || item.Highlight != nil {
					if err := fw.applyCaptureHighlight(ctx, idStr, item.Highlight); err != nil {
						return err
					}
				}
				if _, ok := item.Metadata[interceptedKey]; ok {
					if err := fw.syncIntercepted(ctx, idStr); err != nil {
						return err
					}
				}
				if idStr > maxPairID {
					maxPairID = idStr
				}
				if item.Source != domain.SourceCaptured {
					var srcArgs [2]driver.NamedValue
					srcArgs[0] = nv(1, idStr)
					srcArgs[1] = nv(2, string(item.Source))
					if _, err := fw.exec(ctx, sqlInsertPairSource, srcArgs[:]); err != nil {
						return fmt.Errorf("recording the source of pair %s: %w", item.ID, err)
					}
				}

				if sitemapByName == nil {
					sitemapByName = make(map[string][]sitemapEdge, 16)
					sitemapByID = make(map[int64][]sitemapEdge, 16)
				}
				chain, err := fw.sitemapNodes(ctx, prep.nodes, sitemapByName, sitemapByID)
				if err != nil {
					return fmt.Errorf("adding pair %s to the sitemap: %w", item.ID, err)
				}
				var psArgs [2]driver.NamedValue
				psArgs[0] = nv(1, idStr)
				psArgs[1] = nv(2, chain[0].node)
				if _, err := fw.exec(ctx, sqlInsertPairSitemap, psArgs[:]); err != nil {
					return fmt.Errorf("linking pair %s to the sitemap: %w", item.ID, err)
				}
				reqBucket := sitemapBucket{source: item.Source}
				addSitemap(chain, reqBucket, 1)

				if err := ensureScan(); err != nil {
					return err
				}
				defaultStatus := sql.NullInt64{Int64: -1, Valid: true}
				if scan.containsStr(defaultStatus, idStr) {
					addStatus(-1, 1)
				}
				if inBatchPairs == nil {
					inBatchPairs = make(map[string]batchPairState, 32)
				}
				inBatchPairs[idStr] = batchPairState{
					nodeID:     chain[0].node,
					bucket:     reqBucket,
					statusCode: defaultStatus,
				}
				queueTraffic(idStr)
				capturedPairs++

			case *domain.ProxyResponse:
				prep := respPreps[i]
				idStr := prep.idStr
				var (
					node         sql.NullInt64
					before       sitemapBucket
					beforeStatus sql.NullInt64
					fromBatch    bool
				)
				if st, ok := inBatchPairs[idStr]; ok {
					node = sql.NullInt64{Int64: st.nodeID, Valid: true}
					before = st.bucket
					beforeStatus = st.statusCode
					fromBatch = true
				} else {
					var err error
					node, before, beforeStatus, err = fw.selectSitemapState(ctx, idStr)
					if err != nil {
						return err
					}
				}

				var statusCodeArg driver.Value
				var statusCodeNull sql.NullInt64
				if item.StatusCode > 0 {
					statusCodeArg = int64(item.StatusCode)
					statusCodeNull = sql.NullInt64{Int64: int64(item.StatusCode), Valid: true}
				}
				var respondedAtArg driver.Value
				if !item.RespondedAt.IsZero() {
					respondedAtArg = item.RespondedAt
				}
				var routeNameArg, routeAddrArg driver.Value
				if item.Route != nil {
					routeNameArg = item.Route.Name
					routeAddrArg = item.Route.Address
				}
				var grpcStatusArg driver.Value
				if item.GRPCStatus != nil {
					grpcStatusArg = int64(*item.GRPCStatus)
				}

				var args [12]driver.NamedValue
				args[0] = nv(1, nullStringValue(item.Status))
				args[1] = nv(2, statusCodeArg)
				args[2] = nv(3, []byte(item.Raw))
				args[3] = nv(4, nullStringValue(item.ContentType))
				args[4] = nv(5, cmp.Or(item.Length, "0"))
				args[5] = nv(6, respondedAtArg)
				args[6] = nv(7, routeNameArg)
				args[7] = nv(8, routeAddrArg)
				args[8] = nv(9, nullStringValue(item.OriginProtocol))
				args[9] = nv(10, grpcStatusArg)
				args[10] = nv(11, prep.metaVal)
				args[11] = nv(12, idStr)
				res, err := fw.exec(ctx, sqlUpdateResponse, args[:])
				if err != nil {
					return fmt.Errorf("inserting response %s: %w", item.ID, err)
				}
				if err := changedRow(res, domain.ErrPairNotFound); err != nil {
					if errors.Is(err, domain.ErrPairNotFound) {
						localDroppedResp = append(localDroppedResp, item.ID)
						continue
					}
					return err
				}

				if err := ensureScan(); err != nil {
					return err
				}
				beforeIn := scan.containsStr(beforeStatus, idStr)
				afterIn := scan.containsStr(statusCodeNull, idStr)
				beforeKey := canonicalStatusCode(beforeStatus)
				afterKey := canonicalStatusCode(statusCodeNull)
				if !(beforeIn && afterIn && beforeKey == afterKey) {
					if beforeIn {
						addStatus(beforeKey, -1)
					}
					if afterIn {
						addStatus(afterKey, 1)
					}
				}

				var orderArgs [1]driver.NamedValue
				orderArgs[0] = nv(1, idStr)
				if _, err := fw.exec(ctx, sqlInsertResponseOrder, orderArgs[:]); err != nil {
					return fmt.Errorf("recording the response order: %w", err)
				}
				if _, ok := item.Metadata[interceptedKey]; ok {
					if err := fw.syncIntercepted(ctx, idStr); err != nil {
						return err
					}
				}
				if item.HighlightSet || item.Highlight != nil {
					if err := fw.applyCaptureHighlight(ctx, idStr, item.Highlight); err != nil {
						return err
					}
				}
				if node.Valid {
					after := bucketOf(sql.NullString{String: item.ContentType, Valid: item.ContentType != ""}, statusCodeNull, before.source)
					if before != after {
						if sitemapByID == nil {
							sitemapByID = make(map[int64][]sitemapEdge, 16)
						}
						chain, err := fw.sitemapAncestry(ctx, node.Int64, sitemapByID)
						if err != nil {
							return err
						}
						addSitemap(chain, after, 1)
						addSitemap(chain, before, -1)
					}
					if fromBatch {
						inBatchPairs[idStr] = batchPairState{
							nodeID:     node.Int64,
							bucket:     after,
							statusCode: statusCodeNull,
						}
					}
				}
				queueTraffic(idStr)

				var rqArgs [3]driver.NamedValue
				rqArgs[0] = nv(1, string(messageKindStream))
				rqArgs[1] = nv(2, idStr)
				rqArgs[2] = nv(3, domain.StreamDirectionResponse)
				requeueRes, err := fw.exec(ctx, sqlRequeueStreamMsgs, rqArgs[:])
				if err != nil {
					return fmt.Errorf("re-queueing response stream messages for pair %s: %w", item.ID, err)
				}
				if requeued, err := requeueRes.RowsAffected(); err != nil {
					return fmt.Errorf("counting re-queued stream messages for pair %s: %w", item.ID, err)
				} else if requeued > 0 {
					queuedMessages = true
				}

			case *domain.WebSocketMessage:
				prep := msgPreps[i]
				idStr := prep.idStr
				var isBinary int64
				if item.IsBinary {
					isBinary = 1
				}
				var args [10]driver.NamedValue
				args[0] = nv(1, idStr)
				args[1] = nv(2, item.ConnectionID.String())
				args[2] = nv(3, item.Direction)
				args[3] = nv(4, int64(item.Opcode))
				args[4] = nv(5, int64(item.FrameCount))
				args[5] = nv(6, item.Compressed)
				args[6] = nv(7, item.Payload)
				args[7] = nv(8, isBinary)
				args[8] = nv(9, item.CreatedAt)
				args[9] = nv(10, prep.metaVal)
				if _, err := fw.exec(ctx, sqlInsertWSMessage, args[:]); err != nil {
					return fmt.Errorf("inserting websocket message %s: %w", item.ID, err)
				}
				msgPending = append(msgPending, pendingMessagePair{kind: string(messageKindWebSocket), id: idStr})
				if idStr > maxMsgID {
					maxMsgID = idStr
				}

			case *domain.StreamMessage:
				prep := msgPreps[i]
				idStr := prep.idStr
				payload := item.Payload
				if payload == nil {
					payload = []byte{}
				}
				var flagsArg driver.Value
				if item.Flags != nil {
					flagsArg = int64(*item.Flags)
				}
				var args [9]driver.NamedValue
				args[0] = nv(1, idStr)
				args[1] = nv(2, item.PairID.String())
				args[2] = nv(3, item.Direction)
				args[3] = nv(4, item.Framing)
				args[4] = nv(5, flagsArg)
				args[5] = nv(6, payload)
				args[6] = nv(7, item.Compressed)
				args[7] = nv(8, item.CreatedAt)
				args[8] = nv(9, prep.metaVal)
				if _, err := fw.exec(ctx, sqlInsertStreamMessage, args[:]); err != nil {
					return fmt.Errorf("inserting stream message %s: %w", item.ID, err)
				}
				msgPending = append(msgPending, pendingMessagePair{kind: string(messageKindStream), id: idStr})
				if idStr > maxMsgID {
					maxMsgID = idStr
				}

			case *domain.StreamedPairRecord:
				var args [5]driver.NamedValue
				for idx, d := range []*domain.StreamedDirectionState{item.State.Request, item.State.Response} {
					if d == nil {
						args[idx] = nv(idx+1, nil)
						args[2+idx] = nv(3+idx, nil)
						continue
					}
					args[idx] = nv(idx+1, nullStringValue(d.Framing))
					args[2+idx] = nv(3+idx, nullStringValue(d.Ending))
				}
				args[4] = nv(5, item.PairID.String())
				if _, err := fw.exec(ctx, sqlRecordStreamedPair, args[:]); err != nil {
					return fmt.Errorf("recording streamed state for pair %s: %w", item.PairID, err)
				}

			default:
				return fmt.Errorf("unsupported capture batch item type %T", raw)
			}
		}

		// Flush coalesced high-water marks once per batch.
		if maxPairID != "" {
			if err := fw.advancePairHighWater(ctx, maxPairID); err != nil {
				return err
			}
		}
		if maxMsgID != "" {
			if err := fw.advanceMessageHighWater(ctx, maxMsgID); err != nil {
				return err
			}
		}

		// Flush coalesced status_code_count deltas in deterministic order.
		if len(statusDeltas) > 0 {
			for _, code := range slices.Sorted(maps.Keys(statusDeltas)) {
				if err := fw.addStatusCodeDelta(ctx, code, statusDeltas[code]); err != nil {
					return err
				}
			}
		}

		// Flush coalesced sitemap_source_count and sitemap_count deltas.
		// Positive deltas go first so transient 0 buckets never delete rows
		// before their replacement count lands.
		if len(sitemapSrcDeltas) > 0 {
			for k, d := range sitemapSrcDeltas {
				if d.pairs > 0 || (d.pairs == 0 && d.errors != 0) {
					if err := fw.applySitemapSourceCountDelta(ctx, k.parent, k.node, k.contentType, k.source, d.pairs, d.errors); err != nil {
						return err
					}
				}
			}
			for k, d := range sitemapSrcDeltas {
				if d.pairs < 0 {
					if err := fw.applySitemapSourceCountDelta(ctx, k.parent, k.node, k.contentType, k.source, d.pairs, d.errors); err != nil {
						return err
					}
				}
			}
		}
		if len(sitemapDeltas) > 0 {
			for k, d := range sitemapDeltas {
				if d.pairs > 0 || (d.pairs == 0 && d.errors != 0) {
					if err := fw.applySitemapCountDelta(ctx, k.parent, k.node, k.contentType, d.pairs, d.errors); err != nil {
						return err
					}
				}
			}
			for k, d := range sitemapDeltas {
				if d.pairs < 0 {
					if err := fw.applySitemapCountDelta(ctx, k.parent, k.node, k.contentType, d.pairs, d.errors); err != nil {
						return err
					}
				}
			}
		}

		// Flush deduplicated traffic_index_pending rows in multi-row INSERTs.
		if len(trafficPendingIDs) > 0 {
			if err := fw.insertTrafficIndexPendingBatch(ctx, trafficPendingIDs); err != nil {
				return err
			}
			queuedTraffic = true
		}

		// Flush message_index_pending rows in multi-row INSERTs.
		if len(msgPending) > 0 {
			if err := fw.insertMessageIndexPendingBatch(ctx, msgPending); err != nil {
				return err
			}
			queuedMessages = true
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	if queuedTraffic {
		repo.indexQueued()
	}
	if queuedMessages {
		repo.messageIndexQueued()
	}
	if capturedPairs > 0 {
		repo.pairsCaptured(int64(capturedPairs))
	}
	return localDroppedResp, nil
}

type pendingMessagePair struct {
	kind string
	id   string
}

const multiRowChunkSize = 64

func (fw *fastWriter) insertTrafficIndexPendingBatch(ctx context.Context, ids []string) error {
	for start := 0; start < len(ids); start += multiRowChunkSize {
		end := min(start+multiRowChunkSize, len(ids))
		chunk := ids[start:end]
		if len(chunk) == 1 {
			var args [1]driver.NamedValue
			args[0] = nv(1, chunk[0])
			if _, err := fw.exec(ctx, sqlQueueTrafficIndex, args[:]); err != nil {
				return fmt.Errorf("queueing pair %s for the index: %w", chunk[0], err)
			}
			continue
		}
		var b strings.Builder
		b.Grow(64 + len(chunk)*4)
		b.WriteString(`INSERT INTO traffic_index_pending (request_id) VALUES `)
		args := make([]driver.NamedValue, len(chunk))
		for i, id := range chunk {
			if i > 0 {
				b.WriteString(`, `)
			}
			b.WriteString(`(?)`)
			args[i] = nv(i+1, id)
		}
		b.WriteString(` ON CONFLICT DO NOTHING`)
		if _, err := fw.execSQL(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("queueing %d pairs for the index: %w", len(chunk), err)
		}
	}
	return nil
}

func (fw *fastWriter) insertMessageIndexPendingBatch(ctx context.Context, msgs []pendingMessagePair) error {
	for start := 0; start < len(msgs); start += multiRowChunkSize {
		end := min(start+multiRowChunkSize, len(msgs))
		chunk := msgs[start:end]
		if len(chunk) == 1 {
			var args [2]driver.NamedValue
			args[0] = nv(1, chunk[0].kind)
			args[1] = nv(2, chunk[0].id)
			if _, err := fw.exec(ctx, sqlQueueMessageIndex, args[:]); err != nil {
				return fmt.Errorf("queueing %s message %s for the index: %w", chunk[0].kind, chunk[0].id, err)
			}
			continue
		}
		var b strings.Builder
		b.Grow(72 + len(chunk)*8)
		b.WriteString(`INSERT INTO message_index_pending (kind, message_id) VALUES `)
		args := make([]driver.NamedValue, len(chunk)*2)
		for i, m := range chunk {
			if i > 0 {
				b.WriteString(`, `)
			}
			b.WriteString(`(?, ?)`)
			args[2*i] = nv(2*i+1, m.kind)
			args[2*i+1] = nv(2*i+2, m.id)
		}
		b.WriteString(` ON CONFLICT DO NOTHING`)
		if _, err := fw.execSQL(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("queueing %d messages for the index: %w", len(chunk), err)
		}
	}
	return nil
}
