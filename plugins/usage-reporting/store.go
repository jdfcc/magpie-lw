package usagereporting

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yetone/magpie/internal/appdir"
	_ "github.com/yetone/magpie/internal/sqlitedb"
)

const (
	maxOutboxBytes int64 = 100 << 20
	maxOutboxRows  int64 = 100_000
	batchRows            = 100
	batchBytes     int64 = 240 * 1024
	pruneBatch           = 1000
)

var errStoreClosed = errors.New("usage-reporting store is closed")
var errNoUsageStore = errors.New("usage-reporting store does not exist")

type reportingUsage struct {
	Requests         int64            `json:"requests"`
	Running          int64            `json:"running"`
	Conversations    int64            `json:"conversations"`
	Messages         int64            `json:"messages"`
	UserMessages     int64            `json:"userMessages"`
	AssistantReplies int64            `json:"assistantReplies"`
	Turns            int64            `json:"turns"`
	RunningTurns     int64            `json:"runningTurns"`
	Statuses         map[string]int64 `json:"statuses"`
	UsageStatuses    map[string]int64 `json:"usageStatuses"`
	InputTokens      int64            `json:"inputTokens"`
	OutputTokens     int64            `json:"outputTokens"`
	TotalTokens      int64            `json:"totalTokens"`
	CacheRead        int64            `json:"cacheReadTokens"`
	Reasoning        int64            `json:"reasoningTokens"`
}

type reportingBreakdown struct {
	Key          string `json:"key"`
	Count        int64  `json:"count"`
	LatestTurn   int64  `json:"latestTurn,omitempty"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	TotalTokens  int64  `json:"totalTokens"`
}

type reportingRecent struct {
	At             string `json:"at"`
	ConversationID string `json:"conversationId,omitempty"`
	TurnID         string `json:"turnId,omitempty"`
	TurnOrdinal    int64  `json:"turnOrdinal,omitempty"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	Protocol       string `json:"protocol"`
	Status         string `json:"status"`
	UsageStatus    string `json:"usageStatus"`
	InputTokens    *int64 `json:"inputTokens"`
	OutputTokens   *int64 `json:"outputTokens"`
	TotalTokens    *int64 `json:"totalTokens"`
	Revision       int64  `json:"revision"`
}

type reportingStats struct {
	SourceID  string
	Dropped   int64
	LastAck   string
	Accepted  int64
	Duplicate int64
	Obsolete  int64
	Rejected  int64

	Pending                 int64
	Quarantined             int64
	PendingBytes            int64
	QuarantinedBytes        int64
	OldestPendingAt         string
	OtherDestinationRecords int64
	TotalRecords            int64
	TotalBytes              int64

	Usage          reportingUsage
	ByConversation []reportingBreakdown
	ByProvider     []reportingBreakdown
	ByModel        []reportingBreakdown
	ByProtocol     []reportingBreakdown
	ByStatus       []reportingBreakdown
	ByUsageStatus  []reportingBreakdown
	Recent         []reportingRecent
}

type outboxRow struct {
	ID           int64
	SourceID     string
	Fingerprint  string
	EntityType   string
	EntityID     string
	Revision     int64
	RecordJSON   string
	PayloadBytes int64
	CreatedAt    string
}

// captureResult tells the caller why a capture did or did not write.
// written is a new revision; duplicate is a payload identical to the
// stored state; dropped is the record or queue size limit. Only written
// and duplicate mean the entity state exists.
type captureResult struct {
	written   bool
	duplicate bool
	dropped   bool
}

type ackEntry struct {
	EntityType string `json:"entityType"`
	EntityID   string `json:"entityId"`
	Revision   int64  `json:"revision"`
	Result     string `json:"result"`
	Reason     string `json:"reason"`
}

type storeSlot struct {
	mu     sync.Mutex
	db     *sql.DB
	closed bool
}

func (s *storeSlot) open() (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openLocked()
}

func (s *storeSlot) openLocked() (*sql.DB, error) {
	if s.closed {
		return nil, errStoreClosed
	}
	if s.db != nil {
		return s.db, nil
	}
	dir := appdir.Config()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage-reporting directory: %w", err)
	}
	path := filepath.Join(dir, "usage-reporting.sqlite")
	slashed := filepath.ToSlash(path)
	if len(slashed) >= 2 && slashed[1] == ':' {
		slashed = "/" + slashed
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashed,
		RawQuery: "_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS usage_source (
			source_id TEXT PRIMARY KEY,
			runtime_id TEXT NOT NULL,
			owner_binding TEXT NOT NULL,
			created_at TEXT NOT NULL,
			last_ack_at TEXT,
			dropped_count INTEGER NOT NULL DEFAULT 0,
			accepted_count INTEGER NOT NULL DEFAULT 0,
			duplicate_count INTEGER NOT NULL DEFAULT 0,
			obsolete_count INTEGER NOT NULL DEFAULT 0,
			rejected_count INTEGER NOT NULL DEFAULT 0,
			UNIQUE(runtime_id, owner_binding)
		);
		CREATE TABLE IF NOT EXISTS usage_entity_state (
			source_id TEXT NOT NULL,
			destination_fingerprint TEXT NOT NULL,
			entity_type TEXT NOT NULL,
			entity_id TEXT NOT NULL,
			revision INTEGER NOT NULL,
			payload_hash TEXT NOT NULL,
			snapshot_json TEXT NOT NULL,
			is_terminal INTEGER NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY(source_id, destination_fingerprint, entity_type, entity_id)
		);
		CREATE TABLE IF NOT EXISTS usage_outbox (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			source_id TEXT NOT NULL,
			destination_fingerprint TEXT NOT NULL,
			entity_type TEXT NOT NULL,
			entity_id TEXT NOT NULL,
			revision INTEGER NOT NULL,
			record_json TEXT NOT NULL,
			payload_bytes INTEGER NOT NULL,
			state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'quarantined')),
			attempts INTEGER NOT NULL DEFAULT 0,
			next_attempt_at INTEGER NOT NULL DEFAULT 0,
			last_error_code TEXT,
			created_at TEXT NOT NULL,
			UNIQUE(source_id, destination_fingerprint, entity_type, entity_id, revision)
		);
		CREATE INDEX IF NOT EXISTS usage_due
			ON usage_outbox(source_id, destination_fingerprint, state, next_attempt_at, id);
		CREATE INDEX IF NOT EXISTS usage_retention
			ON usage_outbox(source_id, created_at, id);
		CREATE INDEX IF NOT EXISTS usage_state_retention
			ON usage_entity_state(source_id, is_terminal, updated_at);
		CREATE INDEX IF NOT EXISTS usage_state_reporting
			ON usage_entity_state(source_id, destination_fingerprint, entity_type, updated_at);
		CREATE TABLE IF NOT EXISTS usage_turn_ordinal (
			source_id TEXT NOT NULL,
			destination_fingerprint TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			turn_id TEXT NOT NULL,
			turn_ordinal INTEGER NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY(source_id, destination_fingerprint, turn_id)
		);
		CREATE INDEX IF NOT EXISTS usage_turn_ordinal_conversation
			ON usage_turn_ordinal(source_id, destination_fingerprint, conversation_id, turn_ordinal);
	`); err != nil {
		db.Close()
		return nil, fmt.Errorf("open usage-reporting store: %w", err)
	}
	if err := ensureUsageColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate usage-reporting store: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	s.db = db
	return db, nil
}

// ensureUsageColumns upgrades databases created by earlier builds. SQLite
// has no IF NOT EXISTS for columns, so each one is checked first.
func ensureUsageColumns(db *sql.DB) error {
	columns := []struct {
		name string
		ddl  string
	}{
		{"accepted_count", "accepted_count INTEGER NOT NULL DEFAULT 0"},
		{"duplicate_count", "duplicate_count INTEGER NOT NULL DEFAULT 0"},
		{"obsolete_count", "obsolete_count INTEGER NOT NULL DEFAULT 0"},
		{"rejected_count", "rejected_count INTEGER NOT NULL DEFAULT 0"},
	}
	for _, column := range columns {
		exists, err := usageColumnExists(db, "usage_source", column.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := db.Exec(
			`ALTER TABLE usage_source ADD COLUMN ` + column.ddl,
		); err != nil {
			return err
		}
	}
	return nil
}

func usageColumnExists(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, kind string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// reportingStats reads the local store without creating or changing it.
// The snapshot data is streamed one row at a time so a long retention
// window does not load every record into memory.
func (s *storeSlot) reportingStats(
	runtimeID, ownerBinding, fingerprint string, since time.Time,
) (reportingStats, error) {
	out := emptyReportingStats()
	db, err := s.openReadOnly()
	if errors.Is(err, errNoUsageStore) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer db.Close()

	ok, err := usageTablesExist(db)
	if err != nil {
		return out, err
	}
	if !ok {
		return out, nil
	}
	if err := db.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(payload_bytes), 0) FROM usage_outbox`,
	).Scan(&out.TotalRecords, &out.TotalBytes); err != nil {
		return out, err
	}
	if runtimeID == "" || ownerBinding == "" {
		return out, nil
	}
	err = db.QueryRow(
		`SELECT source_id, dropped_count, COALESCE(last_ack_at, ''),
		        COALESCE(accepted_count, 0), COALESCE(duplicate_count, 0),
		        COALESCE(obsolete_count, 0), COALESCE(rejected_count, 0)
		   FROM usage_source WHERE runtime_id = ? AND owner_binding = ?`,
		runtimeID, ownerBinding,
	).Scan(
		&out.SourceID, &out.Dropped, &out.LastAck,
		&out.Accepted, &out.Duplicate, &out.Obsolete, &out.Rejected,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if fingerprint == "" {
		return out, nil
	}
	ordinals, err := loadTurnOrdinals(db, out.SourceID, fingerprint)
	if err != nil {
		return out, err
	}
	if err := db.QueryRow(
		`SELECT
			COALESCE(SUM(CASE WHEN destination_fingerprint = ? AND state = 'pending' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN destination_fingerprint = ? AND state = 'quarantined' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN destination_fingerprint = ? AND state = 'pending' THEN payload_bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN destination_fingerprint = ? AND state = 'quarantined' THEN payload_bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN destination_fingerprint <> ? THEN 1 ELSE 0 END), 0)
		   FROM usage_outbox WHERE source_id = ?`,
		fingerprint, fingerprint, fingerprint, fingerprint, fingerprint, out.SourceID,
	).Scan(
		&out.Pending, &out.Quarantined, &out.PendingBytes, &out.QuarantinedBytes,
		&out.OtherDestinationRecords,
	); err != nil {
		return out, err
	}
	if err := db.QueryRow(
		`SELECT COALESCE(MIN(created_at), '')
		   FROM usage_outbox
		  WHERE source_id = ? AND destination_fingerprint = ? AND state = 'pending'`,
		out.SourceID, fingerprint,
	).Scan(&out.OldestPendingAt); err != nil {
		return out, err
	}

	entityQuery := `SELECT
			COALESCE(SUM(CASE WHEN entity_type = 'conversation' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entity_type = 'turn' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN entity_type = 'turn' AND is_terminal = 0 THEN 1 ELSE 0 END), 0)
		   FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ?`
	entityArgs := []any{out.SourceID, fingerprint}
	if !since.IsZero() {
		entityQuery += ` AND updated_at >= ?`
		entityArgs = append(entityArgs, timestamp(since))
	}
	if err := db.QueryRow(entityQuery, entityArgs...).Scan(
		&out.Usage.Conversations, &out.Usage.Turns, &out.Usage.RunningTurns,
	); err != nil {
		return out, err
	}

	messageQuery := `SELECT snapshot_json
	                   FROM usage_entity_state
	                  WHERE source_id = ? AND destination_fingerprint = ? AND entity_type = ?`
	messageArgs := []any{out.SourceID, fingerprint, entityMessage}
	if !since.IsZero() {
		messageQuery += ` AND updated_at >= ?`
		messageArgs = append(messageArgs, timestamp(since))
	}
	messageRows, err := db.Query(messageQuery, messageArgs...)
	if err != nil {
		return out, err
	}
	for messageRows.Next() {
		var snapshot string
		if err := messageRows.Scan(&snapshot); err != nil {
			messageRows.Close()
			return out, err
		}
		env, err := decodeEnvelope([]byte(snapshot))
		if err != nil {
			messageRows.Close()
			return out, err
		}
		out.Usage.Messages++
		switch payloadText(env.Payload, "role") {
		case "user":
			out.Usage.UserMessages++
		case "assistant":
			out.Usage.AssistantReplies++
		}
	}
	if err := messageRows.Err(); err != nil {
		messageRows.Close()
		return out, err
	}
	if err := messageRows.Close(); err != nil {
		return out, err
	}

	query := `SELECT snapshot_json, updated_at
	            FROM usage_entity_state
	           WHERE source_id = ? AND destination_fingerprint = ? AND entity_type = ?`
	args := []any{out.SourceID, fingerprint, entityModelRequest}
	if !since.IsZero() {
		query += ` AND updated_at >= ?`
		args = append(args, timestamp(since))
	}
	query += ` ORDER BY updated_at DESC, entity_id ASC`
	rows, err := db.Query(query, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	providers := map[string]reportingBreakdown{}
	models := map[string]reportingBreakdown{}
	protocols := map[string]reportingBreakdown{}
	statuses := map[string]reportingBreakdown{}
	usageStatuses := map[string]reportingBreakdown{}
	conversations := map[string]reportingBreakdown{}
	for rows.Next() {
		var snapshot, updatedAt string
		if err := rows.Scan(&snapshot, &updatedAt); err != nil {
			return out, err
		}
		env, err := decodeEnvelope([]byte(snapshot))
		if err != nil {
			return out, err
		}
		payload := env.Payload
		provider := payloadText(payload, "connectionId")
		model := payloadText(payload, "modelId")
		protocol := payloadText(payload, "protocol")
		status := payloadText(payload, "status")
		usageStatus := payloadText(payload, "usageStatus")
		if provider == "" {
			provider = "unknown"
		}
		if model == "" {
			model = "unknown"
		}
		if protocol == "" {
			protocol = "unknown"
		}
		if status == "" {
			status = "unknown"
		}
		if usageStatus == "" {
			usageStatus = "unknown"
		}
		input, output, total := payloadToken(payload, "inputTokens"),
			payloadToken(payload, "outputTokens"),
			payloadToken(payload, "totalTokens")
		cacheRead := payloadTokenValue(payload, "cacheReadTokens")
		reasoning := payloadTokenValue(payload, "reasoningTokens")
		conversationID := payloadText(payload, "conversationId")
		turnID := payloadText(payload, "turnId")
		if conversationID != "" {
			addTokenTotals(conversations, conversationID, input, output, total)
		}

		out.Usage.Requests++
		if status == "running" {
			out.Usage.Running++
		}
		out.Usage.Statuses[status]++
		out.Usage.UsageStatuses[usageStatus]++
		out.Usage.InputTokens += tokenOrZero(input)
		out.Usage.OutputTokens += tokenOrZero(output)
		out.Usage.TotalTokens += tokenOrZero(total)
		out.Usage.CacheRead += cacheRead
		out.Usage.Reasoning += reasoning

		addBreakdown(providers, provider, input, output, total)
		addBreakdown(models, model, input, output, total)
		addBreakdown(protocols, protocol, input, output, total)
		addBreakdown(statuses, status, input, output, total)
		addBreakdown(usageStatuses, usageStatus, input, output, total)
		if len(out.Recent) < 20 {
			out.Recent = append(out.Recent, reportingRecent{
				At:             updatedAt,
				ConversationID: conversationID,
				TurnID:         turnID,
				TurnOrdinal:    ordinals[turnID],
				Provider:       provider,
				Model:          model,
				Protocol:       protocol,
				Status:         status,
				UsageStatus:    usageStatus,
				InputTokens:    input,
				OutputTokens:   output,
				TotalTokens:    total,
				Revision:       env.Revision,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := rows.Close(); err != nil {
		return out, err
	}

	turnQuery := `SELECT snapshot_json
	                FROM usage_entity_state
	               WHERE source_id = ? AND destination_fingerprint = ? AND entity_type = ?`
	turnArgs := []any{out.SourceID, fingerprint, entityTurn}
	if !since.IsZero() {
		turnQuery += ` AND updated_at >= ?`
		turnArgs = append(turnArgs, timestamp(since))
	}
	turnRows, err := db.Query(turnQuery, turnArgs...)
	if err != nil {
		return out, err
	}
	for turnRows.Next() {
		var snapshot string
		if err := turnRows.Scan(&snapshot); err != nil {
			turnRows.Close()
			return out, err
		}
		env, err := decodeEnvelope([]byte(snapshot))
		if err != nil {
			turnRows.Close()
			return out, err
		}
		conversationID := payloadText(env.Payload, "conversationId")
		if conversationID == "" {
			continue
		}
		turnID := env.EntityID
		if id := payloadText(env.Payload, "turnId"); id != "" {
			turnID = id
		}
		row := conversations[conversationID]
		row.Key = conversationID
		row.Count++
		if ordinal := ordinals[turnID]; ordinal > row.LatestTurn {
			row.LatestTurn = ordinal
		}
		conversations[conversationID] = row
	}
	if err := turnRows.Err(); err != nil {
		turnRows.Close()
		return out, err
	}
	if err := turnRows.Close(); err != nil {
		return out, err
	}
	out.ByConversation = sortedTurnBreakdowns(conversations)
	out.ByProvider = sortedBreakdowns(providers)
	out.ByModel = sortedBreakdowns(models)
	out.ByProtocol = sortedBreakdowns(protocols)
	out.ByStatus = sortedBreakdowns(statuses)
	out.ByUsageStatus = sortedBreakdowns(usageStatuses)
	return out, nil
}

func emptyReportingStats() reportingStats {
	return reportingStats{
		Usage: reportingUsage{
			Statuses:      map[string]int64{},
			UsageStatuses: map[string]int64{},
		},
		ByConversation: []reportingBreakdown{},
		ByProvider:     []reportingBreakdown{},
		ByModel:        []reportingBreakdown{},
		ByProtocol:     []reportingBreakdown{},
		ByStatus:       []reportingBreakdown{},
		ByUsageStatus:  []reportingBreakdown{},
		Recent:         []reportingRecent{},
	}
}

func usageTablesExist(db *sql.DB) (bool, error) {
	var count int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master
		  WHERE type = 'table' AND name IN ('usage_source', 'usage_entity_state', 'usage_outbox')`,
	).Scan(&count); err != nil {
		return false, err
	}
	return count == 3, nil
}

// loadTurnOrdinals reads the local display metadata that maps a hashed
// turn id back to the user's turn number. The table may not exist yet in a
// store written before this metadata was added; that is an empty map, not
// an error, because the dashboard must stay read-only.
func loadTurnOrdinals(db *sql.DB, sourceID, fingerprint string) (map[string]int64, error) {
	out := map[string]int64{}
	var exists int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master
		  WHERE type = 'table' AND name = 'usage_turn_ordinal'`,
	).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return out, nil
	}
	rows, err := db.Query(
		`SELECT turn_id, turn_ordinal
		   FROM usage_turn_ordinal
		  WHERE source_id = ? AND destination_fingerprint = ?`,
		sourceID, fingerprint,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var turnID string
		var ordinal int64
		if err := rows.Scan(&turnID, &ordinal); err != nil {
			return nil, err
		}
		if turnID != "" && ordinal > 0 {
			out[turnID] = ordinal
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *storeSlot) openReadOnly() (*sql.DB, error) {
	path := filepath.Join(appdir.Config(), "usage-reporting.sqlite")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, errNoUsageStore
	} else if err != nil {
		return nil, err
	}
	u := sqliteFileURL(
		path,
		"_pragma=busy_timeout(10000)&mode=ro",
	)
	db, err := sql.Open("sqlite", u)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// discoverWellCodeSourceID reads the source id the WellCode desktop client
// already registered for this runtime. Only the usage_source table is
// touched; no credential, conversation or message content is read.
func discoverWellCodeSourceID(runtimeID string) string {
	if runtimeID == "" {
		return ""
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(
		configDir, "@coding-workspace", "desktop", "acp-data", "coding-workspace.sqlite",
	)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	db, err := sql.Open("sqlite", sqliteFileURL(
		path, "_pragma=busy_timeout(5000)&mode=ro",
	))
	if err != nil {
		return ""
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var sourceID string
	if err := db.QueryRow(
		`SELECT source_id FROM usage_source WHERE runtime_id = ? LIMIT 1`,
		runtimeID,
	).Scan(&sourceID); err != nil {
		return ""
	}
	if _, err := uuid.Parse(sourceID); err != nil {
		return ""
	}
	return sourceID
}

func sqliteFileURL(path, query string) string {
	slashed := filepath.ToSlash(path)
	if len(slashed) >= 2 && slashed[1] == ':' {
		slashed = "/" + slashed
	}
	return (&url.URL{
		Scheme:   "file",
		Path:     slashed,
		RawQuery: query,
	}).String()
}

func payloadText(payload map[string]any, key string) string {
	value, _ := payload[key].(string)
	return value
}

func payloadToken(payload map[string]any, key string) *int64 {
	return safeInt(payload[key])
}

func payloadTokenValue(payload map[string]any, key string) int64 {
	n := safeInt(payload[key])
	if n == nil {
		return 0
	}
	return *n
}

func tokenOrZero(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func addBreakdown(
	out map[string]reportingBreakdown, key string, input, output, total *int64,
) {
	row := out[key]
	row.Key = key
	row.Count++
	row.InputTokens += tokenOrZero(input)
	row.OutputTokens += tokenOrZero(output)
	row.TotalTokens += tokenOrZero(total)
	out[key] = row
}

func addTokenTotals(
	out map[string]reportingBreakdown, key string, input, output, total *int64,
) {
	row := out[key]
	row.Key = key
	row.InputTokens += tokenOrZero(input)
	row.OutputTokens += tokenOrZero(output)
	row.TotalTokens += tokenOrZero(total)
	out[key] = row
}

func sortedBreakdowns(in map[string]reportingBreakdown) []reportingBreakdown {
	out := make([]reportingBreakdown, 0, len(in))
	for _, row := range in {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func sortedTurnBreakdowns(in map[string]reportingBreakdown) []reportingBreakdown {
	out := make([]reportingBreakdown, 0, len(in))
	for _, row := range in {
		if row.Count > 0 {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (s *storeSlot) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
}

func (s *storeSlot) ensureSource(
	runtimeID, ownerBinding, configuredSourceID, fingerprint string,
) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return "", err
	}
	var existing string
	err = db.QueryRow(
		`SELECT source_id FROM usage_source WHERE runtime_id = ? AND owner_binding = ?`,
		runtimeID, ownerBinding,
	).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		if configuredSourceID == "" {
			configuredSourceID = uuid.NewString()
		}
		if _, err := db.Exec(
			`INSERT INTO usage_source(source_id, runtime_id, owner_binding, created_at) VALUES(?, ?, ?, ?)`,
			configuredSourceID, runtimeID, ownerBinding, timestamp(time.Now()),
		); err != nil {
			return "", err
		}
		return configuredSourceID, nil
	}
	if err != nil {
		return "", err
	}
	if configuredSourceID == "" || configuredSourceID == existing {
		return existing, nil
	}
	if err := migrateUsageSource(db, existing, configuredSourceID, fingerprint); err != nil {
		return "", err
	}
	logf("usage source changed from %s to %s; rebuilding terminal outbox", existing, configuredSourceID)
	return configuredSourceID, nil
}

// migrateUsageSource moves the local source to the stable WellCode source
// id. The collector groups a user's usage by source, so a freshly generated
// id can leave records unattributed even though every batch is accepted.
// Terminal state is put back into the outbox because those revisions were
// already acknowledged under the old source and otherwise would never be
// seen under the new one. Only the current destination fingerprint is
// rebuilt; another collector must never receive another destination's data.
func migrateUsageSource(db *sql.DB, oldID, newID, fingerprint string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`UPDATE usage_entity_state SET source_id = ? WHERE source_id = ?`,
		`UPDATE usage_outbox SET source_id = ? WHERE source_id = ?`,
		`UPDATE usage_turn_ordinal SET source_id = ? WHERE source_id = ?`,
		`UPDATE usage_source SET source_id = ? WHERE source_id = ?`,
	} {
		if _, err := tx.Exec(statement, newID, oldID); err != nil {
			return err
		}
	}
	if fingerprint != "" {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO usage_outbox(
				source_id, destination_fingerprint, entity_type, entity_id, revision,
				record_json, payload_bytes, state, attempts, next_attempt_at, created_at
			)
			SELECT source_id, destination_fingerprint, entity_type, entity_id, revision,
			       snapshot_json, length(CAST(snapshot_json AS BLOB)), 'pending', 0, 0, updated_at
			  FROM usage_entity_state
			 WHERE source_id = ? AND destination_fingerprint = ? AND is_terminal = 1
			 ORDER BY updated_at, entity_type, entity_id`,
			newID, fingerprint,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// sourceID reads an existing source without creating one. The uploader uses
// it for queue pressure checks and must not turn a disabled plugin into a
// database write.
func (s *storeSlot) sourceID(runtimeID, ownerBinding string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return "", false, err
	}
	var sourceID string
	err = db.QueryRow(
		`SELECT source_id FROM usage_source WHERE runtime_id = ? AND owner_binding = ?`,
		runtimeID, ownerBinding,
	).Scan(&sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return sourceID, true, nil
}

func (s *storeSlot) capture(sourceID, fingerprint string, env recordEnvelope) (captureResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.captureLocked(sourceID, fingerprint, env)
}

func (s *storeSlot) captureLocked(sourceID, fingerprint string, env recordEnvelope) (captureResult, error) {
	db, err := s.openLocked()
	if err != nil {
		return captureResult{}, err
	}

	tx, err := db.Begin()
	if err != nil {
		return captureResult{}, err
	}
	defer tx.Rollback()

	var previous recordEnvelope
	var previousHash string
	var oldRevision int64
	var oldSnapshot string
	err = tx.QueryRow(
		`SELECT revision, payload_hash, snapshot_json
		   FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ? AND entity_type = ? AND entity_id = ?`,
		sourceID, fingerprint, env.EntityType, env.EntityID,
	).Scan(&oldRevision, &previousHash, &oldSnapshot)
	havePrevious := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return captureResult{}, err
	}

	merged := env.Payload
	if havePrevious {
		decoded, err := decodeEnvelope([]byte(oldSnapshot))
		if err != nil {
			return captureResult{}, fmt.Errorf("read previous entity state: %w", err)
		}
		previous = decoded
		merged = mergePayload(previous.Payload, env.Payload)
	}
	digest, err := canonicalPayload(merged)
	if err != nil {
		return captureResult{}, err
	}
	if havePrevious && previousHash == digest {
		if err := tx.Commit(); err != nil {
			return captureResult{}, err
		}
		return captureResult{duplicate: true}, nil
	}

	next := env
	next.Payload = merged
	next.Revision = oldRevision + 1
	if next.MetricAt == "" {
		next.MetricAt = next.OccurredAt
	}
	if havePrevious {
		next.MetricAt = previous.MetricAt
	}
	if err := validateEnvelope(next); err != nil {
		return captureResult{}, err
	}
	data, err := marshalRecord(next)
	if err != nil {
		return captureResult{}, err
	}

	var queuedRows, queuedBytes int64
	if err := tx.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(payload_bytes), 0) FROM usage_outbox`,
	).Scan(&queuedRows, &queuedBytes); err != nil {
		return captureResult{}, err
	}
	if len(data) > maxRecordBytes ||
		queuedBytes+int64(len(data)) > maxOutboxBytes ||
		queuedRows >= maxOutboxRows {
		if _, err := tx.Exec(
			`UPDATE usage_source SET dropped_count = dropped_count + 1 WHERE source_id = ?`, sourceID,
		); err != nil {
			return captureResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return captureResult{}, err
		}
		return captureResult{dropped: true}, nil
	}

	terminal := 0
	if status, _ := next.Payload["status"].(string); status != "running" {
		terminal = 1
	}
	if _, err := tx.Exec(`
		INSERT INTO usage_entity_state(
			source_id, destination_fingerprint, entity_type, entity_id, revision,
			payload_hash, snapshot_json, is_terminal, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_id, destination_fingerprint, entity_type, entity_id) DO UPDATE SET
			revision = excluded.revision,
			payload_hash = excluded.payload_hash,
			snapshot_json = excluded.snapshot_json,
			is_terminal = excluded.is_terminal,
			updated_at = excluded.updated_at`,
		sourceID, fingerprint, next.EntityType, next.EntityID, next.Revision,
		digest, string(data), terminal, next.OccurredAt,
	); err != nil {
		return captureResult{}, err
	}
	if _, err := tx.Exec(`
		INSERT INTO usage_outbox(
			source_id, destination_fingerprint, entity_type, entity_id, revision,
			record_json, payload_bytes, state, created_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, 'pending', ?)`,
		sourceID, fingerprint, next.EntityType, next.EntityID, next.Revision,
		string(data), int64(len(data)), next.OccurredAt,
	); err != nil {
		return captureResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return captureResult{}, err
	}
	return captureResult{written: true}, nil
}

// captureIfAbsent writes the first revision of an entity only. Replaying
// the same request must not reopen a turn another turn already completed,
// nor rewrite a conversation's creation record.
func (s *storeSlot) captureIfAbsent(sourceID, fingerprint string, env recordEnvelope) (captureResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return captureResult{}, err
	}
	env.Revision = 1
	if env.MetricAt == "" {
		env.MetricAt = env.OccurredAt
	}
	if err := validateEnvelope(env); err != nil {
		return captureResult{}, err
	}
	turnConversationID := ""
	if env.EntityType == entityTurn {
		turnConversationID = payloadText(env.Payload, "conversationId")
	}

	tx, err := db.Begin()
	if err != nil {
		return captureResult{}, err
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRow(
		`SELECT 1 FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ? AND entity_type = ? AND entity_id = ?`,
		sourceID, fingerprint, env.EntityType, env.EntityID,
	).Scan(&exists)
	if err == nil {
		if err := rememberTurnOrdinal(
			tx, sourceID, fingerprint, turnConversationID, env.EntityID,
			env.TurnOrdinal, env.OccurredAt,
		); err != nil {
			return captureResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return captureResult{}, err
		}
		return captureResult{duplicate: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return captureResult{}, err
	}

	data, err := marshalRecord(env)
	if err != nil {
		return captureResult{}, err
	}
	var queuedRows, queuedBytes int64
	if err := tx.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(payload_bytes), 0) FROM usage_outbox`,
	).Scan(&queuedRows, &queuedBytes); err != nil {
		return captureResult{}, err
	}
	if len(data) > maxRecordBytes ||
		queuedBytes+int64(len(data)) > maxOutboxBytes ||
		queuedRows >= maxOutboxRows {
		if _, err := tx.Exec(
			`UPDATE usage_source SET dropped_count = dropped_count + 1 WHERE source_id = ?`, sourceID,
		); err != nil {
			return captureResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return captureResult{}, err
		}
		return captureResult{dropped: true}, nil
	}

	terminal := 0
	if status, _ := env.Payload["status"].(string); status != "running" {
		terminal = 1
	}
	digest, err := canonicalPayload(env.Payload)
	if err != nil {
		return captureResult{}, err
	}
	if _, err := tx.Exec(`
		INSERT INTO usage_entity_state(
			source_id, destination_fingerprint, entity_type, entity_id, revision,
			payload_hash, snapshot_json, is_terminal, updated_at
		) VALUES(?, ?, ?, ?, 1, ?, ?, ?, ?)`,
		sourceID, fingerprint, env.EntityType, env.EntityID,
		digest, string(data), terminal, env.OccurredAt,
	); err != nil {
		return captureResult{}, err
	}
	if _, err := tx.Exec(`
		INSERT INTO usage_outbox(
			source_id, destination_fingerprint, entity_type, entity_id, revision,
			record_json, payload_bytes, state, created_at
		) VALUES(?, ?, ?, ?, 1, ?, ?, 'pending', ?)`,
		sourceID, fingerprint, env.EntityType, env.EntityID,
		string(data), int64(len(data)), env.OccurredAt,
	); err != nil {
		return captureResult{}, err
	}
	if err := rememberTurnOrdinal(
		tx, sourceID, fingerprint, turnConversationID, env.EntityID,
		env.TurnOrdinal, env.OccurredAt,
	); err != nil {
		return captureResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return captureResult{}, err
	}
	return captureResult{written: true}, nil
}

// rememberTurnOrdinal keeps the user's exact turn number for the local
// Usage reporting page. It is written in the same transaction as the turn
// entity, and never enters the record envelope sent to the collector.
func rememberTurnOrdinal(
	tx *sql.Tx, sourceID, fingerprint, conversationID, turnID string,
	ordinal int64, at string,
) error {
	if ordinal <= 0 || ordinal > maxSafeInteger ||
		conversationID == "" || turnID == "" {
		return nil
	}
	if at == "" {
		at = timestamp(time.Now())
	}
	_, err := tx.Exec(`
		INSERT INTO usage_turn_ordinal(
			source_id, destination_fingerprint, conversation_id, turn_id,
			turn_ordinal, created_at
		) VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_id, destination_fingerprint, turn_id) DO UPDATE SET
			conversation_id = excluded.conversation_id,
			turn_ordinal = excluded.turn_ordinal`,
		sourceID, fingerprint, conversationID, turnID, ordinal, at,
	)
	return err
}

// completeTurnsBefore closes any running turn of the same conversation
// that precedes the user turn now being observed. A skipped turn (one
// whose requests all went to unselected providers) is closed too, so it
// does not stay running until the next restart. This is derived from HTTP
// requests, not an agent's turn.state event.
func (s *storeSlot) completeTurnsBefore(
	sourceID, fingerprint, conversationID, currentTurnID string, now time.Time,
) (bool, error) {
	if conversationID == "" {
		return false, nil
	}
	s.mu.Lock()
	db, err := s.openLocked()
	if err != nil {
		s.mu.Unlock()
		return false, err
	}
	rows, err := db.Query(
		`SELECT entity_id, revision, snapshot_json
		   FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ?
		    AND entity_type = ? AND is_terminal = 0
		  ORDER BY rowid`,
		sourceID, fingerprint, entityTurn,
	)
	if err != nil {
		s.mu.Unlock()
		return false, err
	}
	type runningTurn struct {
		entityID string
		revision int64
		snapshot string
	}
	var running []runningTurn
	for rows.Next() {
		var row runningTurn
		if err := rows.Scan(&row.entityID, &row.revision, &row.snapshot); err != nil {
			rows.Close()
			s.mu.Unlock()
			return false, err
		}
		if row.entityID == currentTurnID {
			continue
		}
		running = append(running, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.mu.Unlock()
		return false, err
	}
	rows.Close()
	s.mu.Unlock()

	at := timestamp(now)
	written := false
	for _, row := range running {
		env, err := decodeEnvelope([]byte(row.snapshot))
		if err != nil {
			logf("skipping an unreadable running turn: %v", err)
			continue
		}
		if payloadText(env.Payload, "conversationId") != conversationID {
			continue
		}
		if status, _ := env.Payload["status"].(string); status != "running" {
			continue
		}
		result, err := s.capture(sourceID, fingerprint, recordEnvelope{
			EntityType: entityTurn,
			EntityID:   env.EntityID,
			Revision:   row.revision + 1,
			MetricAt:   env.MetricAt,
			OccurredAt: at,
			Payload:    turnTerminalPayload(env.Payload, "completed", now),
		})
		if err != nil {
			return written, err
		}
		if result.dropped {
			logf("dropping the completed revision of a turn: queue capacity reached")
			continue
		}
		if result.written {
			written = true
		}
	}
	return written, nil
}

func marshalRecord(env recordEnvelope) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}

// recoverRunningAll turns every persisted running turn or model_request
// into a terminal interrupted revision. It is independent of the current
// destination: each row keeps the fingerprint it was captured under.
func (s *storeSlot) recoverRunningAll(now time.Time) error {
	s.mu.Lock()
	db, err := s.openLocked()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	rows, err := db.Query(
		`SELECT source_id, destination_fingerprint, entity_type, snapshot_json
		   FROM usage_entity_state
		  WHERE entity_type IN (?, ?) AND is_terminal = 0
		  ORDER BY rowid`,
		entityTurn, entityModelRequest,
	)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	type runningRow struct {
		sourceID    string
		fingerprint string
		entityType  string
		snapshot    string
	}
	var running []runningRow
	for rows.Next() {
		var row runningRow
		if err := rows.Scan(&row.sourceID, &row.fingerprint, &row.entityType, &row.snapshot); err != nil {
			rows.Close()
			s.mu.Unlock()
			return err
		}
		running = append(running, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.mu.Unlock()
		return err
	}
	rows.Close()
	s.mu.Unlock()

	at := timestamp(now)
	for _, row := range running {
		env, err := decodeEnvelope([]byte(row.snapshot))
		if err != nil {
			logf("skipping an unreadable running record: %v", err)
			continue
		}
		if status, _ := env.Payload["status"].(string); status != "running" {
			continue
		}
		var payload map[string]any
		switch env.EntityType {
		case entityTurn:
			payload = interruptTurnPayload(env.Payload, now)
		case entityModelRequest:
			payload = interruptModelRequestPayload(env.Payload, now)
		default:
			continue
		}
		result, err := s.capture(row.sourceID, row.fingerprint, recordEnvelope{
			EntityType: env.EntityType,
			EntityID:   env.EntityID,
			Revision:   env.Revision + 1,
			MetricAt:   env.MetricAt,
			OccurredAt: at,
			Payload:    payload,
		})
		if err != nil {
			return err
		}
		if result.dropped {
			logf("dropping the interrupted revision of %s: queue capacity reached", env.EntityID)
			continue
		}
	}
	return nil
}

func (s *storeSlot) prune(sourceID string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	outboxCutoff := timestamp(now.Add(-7 * 24 * time.Hour))
	res, err := tx.Exec(`
		DELETE FROM usage_outbox
		 WHERE id IN (
			SELECT id FROM usage_outbox
			 WHERE source_id = ? AND created_at < ?
			 ORDER BY id LIMIT ?
		 )`, sourceID, outboxCutoff, pruneBatch)
	if err != nil {
		return err
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if deleted > 0 {
		if _, err := tx.Exec(
			`UPDATE usage_source SET dropped_count = dropped_count + ? WHERE source_id = ?`,
			deleted, sourceID,
		); err != nil {
			return err
		}
	}

	stateCutoff := timestamp(now.Add(-30 * 24 * time.Hour))
	if _, err := tx.Exec(`
		DELETE FROM usage_entity_state
		 WHERE rowid IN (
			SELECT rowid FROM usage_entity_state
			 WHERE source_id = ? AND is_terminal = 1 AND updated_at < ?
			 ORDER BY rowid LIMIT ?
		 )`, sourceID, stateCutoff, pruneBatch,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		DELETE FROM usage_turn_ordinal
		 WHERE rowid IN (
			SELECT rowid FROM usage_turn_ordinal
			 WHERE source_id = ? AND created_at < ?
			 ORDER BY rowid LIMIT ?
		 )`, sourceID, stateCutoff, pruneBatch,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// backfillMessages reconstructs the message entities WellCode emits beside
// its turn and model_request entities. Magpie's earlier reports did not
// include them, so a collector that builds its conversation and reply
// figures from messages can keep showing zero even though requests were
// accepted. Only local records for this source and destination are used;
// no request body or model text is read.
func (s *storeSlot) backfillMessages(sourceID, fingerprint string, since time.Time) (int, error) {
	if sourceID == "" || fingerprint == "" {
		return 0, nil
	}
	s.mu.Lock()
	db, err := s.openLocked()
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	existing := map[string]bool{}
	rows, err := db.Query(
		`SELECT entity_id FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ? AND entity_type = ?`,
		sourceID, fingerprint, entityMessage,
	)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	for rows.Next() {
		var entityID string
		if err := rows.Scan(&entityID); err != nil {
			rows.Close()
			s.mu.Unlock()
			return 0, err
		}
		existing[entityID] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.mu.Unlock()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		s.mu.Unlock()
		return 0, err
	}

	type seed struct {
		entityID  string
		payload   map[string]any
		at        time.Time
		assistant bool
		status    string
	}
	var seeds []seed

	turnRows, err := db.Query(
		`SELECT snapshot_json, updated_at
		   FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ?
		    AND entity_type = ? AND updated_at >= ?
		  ORDER BY updated_at, entity_id`,
		sourceID, fingerprint, entityTurn, timestamp(since),
	)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	for turnRows.Next() {
		var snapshot, updatedAt string
		if err := turnRows.Scan(&snapshot, &updatedAt); err != nil {
			turnRows.Close()
			s.mu.Unlock()
			return 0, err
		}
		env, err := decodeEnvelope([]byte(snapshot))
		if err != nil {
			continue
		}
		conversationID := payloadText(env.Payload, "conversationId")
		turnID := payloadText(env.Payload, "turnId")
		if turnID == "" {
			turnID = env.EntityID
		}
		entityID := messageUserEntityID(turnID)
		if conversationID == "" || entityID == "" || existing[entityID] {
			continue
		}
		at := payloadTimestamp(env.Payload, "startedAt")
		if at.IsZero() {
			at = parseTimestamp(updatedAt)
		}
		if at.IsZero() {
			at = time.Now()
		}
		seeds = append(seeds, seed{
			entityID: entityID,
			payload:  messageUserPayload(conversationID, turnID, at),
			at:       at,
		})
	}
	if err := turnRows.Err(); err != nil {
		turnRows.Close()
		s.mu.Unlock()
		return 0, err
	}
	if err := turnRows.Close(); err != nil {
		s.mu.Unlock()
		return 0, err
	}

	requestRows, err := db.Query(
		`SELECT entity_id, snapshot_json, updated_at
		   FROM usage_entity_state
		  WHERE source_id = ? AND destination_fingerprint = ?
		    AND entity_type = ? AND is_terminal = 1 AND updated_at >= ?
		  ORDER BY updated_at, entity_id`,
		sourceID, fingerprint, entityModelRequest, timestamp(since),
	)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	for requestRows.Next() {
		var requestID, snapshot, updatedAt string
		if err := requestRows.Scan(&requestID, &snapshot, &updatedAt); err != nil {
			requestRows.Close()
			s.mu.Unlock()
			return 0, err
		}
		env, err := decodeEnvelope([]byte(snapshot))
		if err != nil {
			continue
		}
		conversationID := payloadText(env.Payload, "conversationId")
		turnID := payloadText(env.Payload, "turnId")
		status := payloadText(env.Payload, "status")
		if conversationID == "" || turnID == "" || status == "" || status == "running" {
			continue
		}
		entityID := messageAssistantEntityID(turnID, requestID)
		if entityID == "" || existing[entityID] {
			continue
		}
		at := payloadTimestamp(env.Payload, "finishedAt")
		if at.IsZero() {
			at = parseTimestamp(updatedAt)
		}
		if at.IsZero() {
			at = time.Now()
		}
		seeds = append(seeds, seed{
			entityID:  entityID,
			payload:   messageAssistantPayload(conversationID, turnID, status, at),
			at:        at,
			assistant: true,
			status:    status,
		})
	}
	if err := requestRows.Err(); err != nil {
		requestRows.Close()
		s.mu.Unlock()
		return 0, err
	}
	if err := requestRows.Close(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	s.mu.Unlock()

	written := 0
	for _, item := range seeds {
		occurredAt := timestamp(item.at)
		result, err := s.captureIfAbsent(
			sourceID,
			fingerprint,
			recordEnvelope{
				EntityType: entityMessage,
				EntityID:   item.entityID,
				Revision:   1,
				MetricAt:   occurredAt,
				OccurredAt: occurredAt,
				Payload:    item.payload,
			},
		)
		if err != nil {
			return written, err
		}
		if result.written {
			written++
		}
	}
	return written, nil
}

func payloadTimestamp(payload map[string]any, key string) time.Time {
	return parseTimestamp(payloadText(payload, key))
}

func parseTimestamp(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return at
}

func (s *storeSlot) batch(sourceID, fingerprint string, now time.Time) ([]outboxRow, int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return nil, 0, 0, err
	}
	rows, err := db.Query(`
		SELECT id, source_id, destination_fingerprint, entity_type, entity_id, revision,
		       record_json, payload_bytes, created_at
		  FROM usage_outbox
		 WHERE source_id = ? AND destination_fingerprint = ? AND state = 'pending'
		   AND next_attempt_at <= ?
		 ORDER BY id LIMIT ?`,
		sourceID, fingerprint, now.UnixMilli(), batchRows,
	)
	if err != nil {
		return nil, 0, 0, err
	}
	var out []outboxRow
	var bytesUsed int64
	for rows.Next() {
		var row outboxRow
		if err := rows.Scan(
			&row.ID, &row.SourceID, &row.Fingerprint, &row.EntityType, &row.EntityID,
			&row.Revision, &row.RecordJSON, &row.PayloadBytes, &row.CreatedAt,
		); err != nil {
			rows.Close()
			return nil, 0, 0, err
		}
		if bytesUsed+row.PayloadBytes > batchBytes {
			break
		}
		bytesUsed += row.PayloadBytes
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, 0, err
	}
	if err := rows.Close(); err != nil {
		return nil, 0, 0, err
	}
	pending, dropped, err := s.healthLocked(db, sourceID)
	if err != nil {
		return nil, 0, 0, err
	}
	return out, pending, dropped, nil
}

func (s *storeSlot) acknowledge(sourceID, fingerprint string, rows []outboxRow, ack []ackEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return err
	}
	type key struct {
		EntityType string
		EntityID   string
		Revision   int64
	}
	sent := make(map[key]int64, len(rows))
	for _, row := range rows {
		sent[key{row.EntityType, row.EntityID, row.Revision}] = row.ID
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	counts := map[string]int64{}
	for _, entry := range ack {
		id, ok := sent[key{entry.EntityType, entry.EntityID, entry.Revision}]
		if !ok {
			continue
		}
		counts[entry.Result]++
		switch entry.Result {
		case "accepted", "duplicate", "obsolete":
			if _, err := tx.Exec(
				`DELETE FROM usage_outbox
				  WHERE id = ? AND source_id = ? AND destination_fingerprint = ?`,
				id, sourceID, fingerprint,
			); err != nil {
				return err
			}
		case "rejected":
			reason := limitText(entry.Reason, 100)
			if reason == "" {
				reason = "rejected"
			}
			if _, err := tx.Exec(
				`UPDATE usage_outbox SET state = 'quarantined', last_error_code = ?
				  WHERE id = ? AND source_id = ? AND destination_fingerprint = ?`,
				reason, id, sourceID, fingerprint,
			); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(
		`UPDATE usage_source SET
			last_ack_at = ?,
			accepted_count = accepted_count + ?,
			duplicate_count = duplicate_count + ?,
			obsolete_count = obsolete_count + ?,
			rejected_count = rejected_count + ?
		  WHERE source_id = ?`,
		timestamp(time.Now()),
		counts["accepted"], counts["duplicate"], counts["obsolete"], counts["rejected"],
		sourceID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *storeSlot) deferRows(ids []int64, at time.Time, code string) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return err
	}
	code = limitText(code, 100)
	if code == "" {
		code = "unknown"
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(
			`UPDATE usage_outbox
			    SET attempts = attempts + 1, next_attempt_at = ?, last_error_code = ?
			  WHERE id = ? AND state = 'pending'`,
			at.UnixMilli(), code, id,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *storeSlot) health(sourceID string) (pending, dropped int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.openLocked()
	if err != nil {
		return 0, 0, err
	}
	return s.healthLocked(db, sourceID)
}

func (s *storeSlot) healthLocked(db *sql.DB, sourceID string) (pending, dropped int64, err error) {
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM usage_outbox WHERE source_id = ? AND state = 'pending'`, sourceID,
	).Scan(&pending); err != nil {
		return 0, 0, err
	}
	if err := db.QueryRow(
		`SELECT dropped_count FROM usage_source WHERE source_id = ?`, sourceID,
	).Scan(&dropped); err != nil {
		return 0, 0, err
	}
	return pending, dropped, nil
}

type httpStatusError struct {
	code int
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("usage upload returned HTTP %d", e.code)
}

func (e *httpStatusError) HTTPStatus() int { return e.code }

var errMalformedAck = errors.New("malformed usage ack")

func statusCode(err error) string {
	if err == nil {
		return ""
	}
	var hs *httpStatusError
	if errors.As(err, &hs) && hs.code >= 100 && hs.code <= 999 {
		return fmt.Sprintf("http_%d", hs.code)
	}
	if errors.Is(err, errMalformedAck) {
		return "malformed_ack"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return "transport"
	}
	return "unknown"
}
