// Durable state. PostgreSQL is the source of truth for session events, audit
// evidence, spans, artifacts and the token budget. JSONL remains only for the
// offline unit tests, which run without a database.
package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool *pgxpool.Pool
	mu   sync.Mutex
}

var (
	storeMu     sync.Mutex
	activeDB    *Store
	storeInited bool
)

// InitStore connects to PostgreSQL, waits for readiness, and creates the
// schema. A missing DSN leaves the process on the offline JSONL path.
func InitStore(cfg Config) (*Store, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	if storeInited {
		return activeDB, nil
	}
	storeInited = true
	dsn := Env("HARNESS_PG_DSN", "")
	if dsn == "" {
		return nil, nil
	}
	ctx := context.Background()
	var pool *pgxpool.Pool
	var err error
	for i := 0; i < 40; i++ {
		pool, err = pgxpool.New(ctx, dsn)
		if err == nil {
			if pingErr := pool.Ping(ctx); pingErr == nil {
				break
			}
			pool.Close()
			err = fmt.Errorf("ping failed")
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return nil, fmt.Errorf("postgres connect: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	activeDB = s
	log.Printf("store: postgres ready")
	return s, nil
}

func ActiveStore() *Store {
	storeMu.Lock()
	defer storeMu.Unlock()
	return activeDB
}

func (s *Store) migrate(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS session_events (
  seq BIGSERIAL PRIMARY KEY, session_id TEXT NOT NULL, type TEXT,
  payload JSONB NOT NULL, ts TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS session_events_session_idx ON session_events(session_id, seq);
CREATE TABLE IF NOT EXISTS audit_events (
  seq BIGSERIAL PRIMARY KEY, type TEXT, payload JSONB NOT NULL,
  prev_hash TEXT, hash TEXT, ts TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS spans (
  seq BIGSERIAL PRIMARY KEY, trace_id TEXT, span_id TEXT, name TEXT, service TEXT,
  payload JSONB NOT NULL, ts TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS artifacts (
  id TEXT PRIMARY KEY, session_id TEXT, name TEXT, content TEXT,
  ts TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS budget (
  session_id TEXT PRIMARY KEY, used BIGINT NOT NULL DEFAULT 0, budget BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS tenant_budget (
  tenant TEXT NOT NULL, session_id TEXT NOT NULL, used BIGINT NOT NULL DEFAULT 0,
  budget BIGINT NOT NULL, PRIMARY KEY (tenant, session_id)
);
CREATE TABLE IF NOT EXISTS session_tenants (
  session_id TEXT PRIMARY KEY, tenant TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS approvals (
  approval_id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, session_id TEXT NOT NULL,
  tenant TEXT NOT NULL, tool TEXT NOT NULL, args JSONB NOT NULL,
  status TEXT NOT NULL, decision TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(), resolved_at TIMESTAMPTZ
);
CREATE TABLE IF NOT EXISTS svid_issuance (
  serial TEXT PRIMARY KEY, spiffe_id TEXT NOT NULL,
  issued_at TIMESTAMPTZ NOT NULL DEFAULT now(), expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS svid_revocations (
  serial TEXT PRIMARY KEY, spiffe_id TEXT NOT NULL, reason TEXT NOT NULL,
  revoked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS svid_revoked_identities (
  spiffe_id TEXT PRIMARY KEY, reason TEXT NOT NULL,
  revoked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`
	_, err := s.pool.Exec(ctx, ddl)
	return err
}

// classify maps a JSONL directory/name pair to a durable table and a filter.
func classify(dir, name string) (table, filter string) {
	switch {
	case strings.HasSuffix(dir, "sessions"):
		return "session_events", name
	case strings.HasSuffix(dir, "audit"):
		return "audit_events", ""
	case strings.HasSuffix(dir, "telemetry"):
		return "spans", ""
	case strings.HasSuffix(dir, "artifacts"):
		return "artifacts", ""
	}
	return "", ""
}

func (s *Store) Append(ctx context.Context, dir, name string, value any) error {
	table, filter := classify(dir, name)
	if table == "" {
		return fmt.Errorf("no durable table for %s", dir)
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// value may be a typed struct (Span) or a map. Round-trip through JSON so
	// every caller gets the same indexed columns.
	event := map[string]any{}
	if err := json.Unmarshal(payload, &event); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch table {
	case "session_events":
		_, err = s.pool.Exec(ctx,
			`INSERT INTO session_events(session_id, type, payload) VALUES($1,$2,$3)`,
			filter, fmt.Sprint(event["type"]), payload)
		if err == nil {
			if tenant, _ := event["tenant"].(string); tenant != "" {
				_, _ = s.pool.Exec(ctx,
					`INSERT INTO session_tenants(session_id, tenant) VALUES($1,$2)
					 ON CONFLICT (session_id) DO NOTHING`, filter, tenant)
			}
		}
	case "spans":
		_, err = s.pool.Exec(ctx,
			`INSERT INTO spans(trace_id, span_id, name, service, payload) VALUES($1,$2,$3,$4,$5)`,
			fmt.Sprint(event["trace_id"]), fmt.Sprint(event["span_id"]),
			fmt.Sprint(event["name"]), fmt.Sprint(event["service"]), payload)
	case "audit_events":
		var prev string
		_ = s.pool.QueryRow(ctx, `SELECT hash FROM audit_events ORDER BY seq DESC LIMIT 1`).Scan(&prev)
		sum := sha256.Sum256([]byte(prev + string(payload)))
		hash := hex.EncodeToString(sum[:])
		_, err = s.pool.Exec(ctx,
			`INSERT INTO audit_events(type, payload, prev_hash, hash) VALUES($1,$2,$3,$4)`,
			fmt.Sprint(event["type"]), payload, prev, hash)
	case "artifacts":
		_, err = s.pool.Exec(ctx,
			`INSERT INTO artifacts(id, session_id, name, content) VALUES($1,$2,$3,$4)
			 ON CONFLICT (id) DO UPDATE SET content=EXCLUDED.content, ts=now()`,
			fmt.Sprint(event["id"]), fmt.Sprint(event["session_id"]),
			fmt.Sprint(event["name"]), fmt.Sprint(event["content"]))
	}
	return err
}

func (s *Store) Replay(ctx context.Context, dir, name string) ([]map[string]any, error) {
	table, filter := classify(dir, name)
	if table == "" {
		return nil, fmt.Errorf("no durable table for %s", dir)
	}
	var query string
	var args []any
	switch table {
	case "session_events":
		query, args = `SELECT payload FROM session_events WHERE session_id=$1 ORDER BY seq`, []any{filter}
	case "audit_events":
		query = `SELECT payload FROM audit_events ORDER BY seq`
	case "spans":
		query = `SELECT payload FROM spans ORDER BY seq`
	case "artifacts":
		query, args = `SELECT payload FROM artifacts WHERE id=$1`, []any{filter}
	default:
		return nil, errors.New("unsupported replay table")
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var event map[string]any
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

// PutArtifact writes a published artifact to the durable store.
func (s *Store) PutArtifact(ctx context.Context, id, sessionID, name, content string) error {
	return s.Append(ctx, "/data/artifacts", id, map[string]any{
		"id": id, "session_id": sessionID, "name": name, "content": content,
	})
}

func (s *Store) GetArtifact(ctx context.Context, id string) (string, error) {
	var content string
	err := s.pool.QueryRow(ctx, `SELECT content FROM artifacts WHERE id=$1`, id).Scan(&content)
	return content, err
}

// Consume atomically reserves tokens. It returns the remaining budget and a
// boolean that is false when the budget would be exceeded.
func (s *Store) Consume(ctx context.Context, sessionID string, tokens, budget int64) (int64, bool, error) {
	var used int64
	err := s.pool.QueryRow(ctx, `
INSERT INTO budget(session_id, used, budget) VALUES($1,$2,$3)
ON CONFLICT (session_id) DO UPDATE
  SET used = budget.used + EXCLUDED.used
  WHERE budget.used + EXCLUDED.used <= budget.budget
RETURNING used`, sessionID, tokens, budget).Scan(&used)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return budget - used, true, nil
}

// ConsumeTenant reserves tokens against a per-tenant budget.
func (s *Store) ConsumeTenant(ctx context.Context, tenant, sessionID string, tokens, budget int64) (int64, bool, error) {
	var used int64
	err := s.pool.QueryRow(ctx, `
INSERT INTO tenant_budget(tenant, session_id, used, budget) VALUES($1,$2,$3,$4)
ON CONFLICT (tenant, session_id) DO UPDATE
  SET used = tenant_budget.used + EXCLUDED.used
  WHERE tenant_budget.used + EXCLUDED.used <= tenant_budget.budget
RETURNING used`, tenant, sessionID, tokens, budget).Scan(&used)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return budget - used, true, nil
}

func (s *Store) TenantUsage(ctx context.Context) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant, count(*) AS sessions, sum(used) AS tokens, max(budget) AS budget
		 FROM tenant_budget GROUP BY tenant ORDER BY tenant`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var tenant string
		var sessions, tokens, budget int64
		if err := rows.Scan(&tenant, &sessions, &tokens, &budget); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"tenant": tenant, "sessions": sessions, "tokens": tokens, "budget": budget,
		})
	}
	return out, rows.Err()
}

func (s *Store) SessionTenant(ctx context.Context, sessionID string) (string, error) {
	var tenant string
	err := s.pool.QueryRow(ctx,
		`SELECT tenant FROM session_tenants WHERE session_id=$1`, sessionID).Scan(&tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return tenant, err
}

func (s *Store) CreateApproval(ctx context.Context, id, threadID, sessionID, tenant, tool string, args any) error {
	payload, err := json.Marshal(args)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO approvals(approval_id, thread_id, session_id, tenant, tool, args, status)
		 VALUES($1,$2,$3,$4,$5,$6,'pending')`, id, threadID, sessionID, tenant, tool, payload)
	return err
}

func (s *Store) ListApprovals(ctx context.Context, status string) ([]map[string]any, error) {
	query := `SELECT approval_id, thread_id, session_id, tenant, tool, args, status, decision, created_at
	          FROM approvals`
	args := []any{}
	if status != "" {
		query += ` WHERE status=$1`
		args = append(args, status)
	}
	query += ` ORDER BY created_at DESC LIMIT 100`
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, thread, session, tenant, tool, st, decision string
		var raw []byte
		var created time.Time
		if err := rows.Scan(&id, &thread, &session, &tenant, &tool, &raw, &st, &decision, &created); err != nil {
			return nil, err
		}
		var detail any
		_ = json.Unmarshal(raw, &detail)
		out = append(out, map[string]any{
			"approval_id": id, "thread_id": thread, "session_id": session,
			"tenant": tenant, "tool": tool, "args": detail,
			"status": st, "decision": decision, "created_at": created,
		})
	}
	return out, rows.Err()
}

func (s *Store) ResolveApproval(ctx context.Context, id, decision string) (map[string]any, error) {
	status := "rejected"
	if decision == "approve" {
		status = "approved"
	}
	var threadID, sessionID, tenant string
	err := s.pool.QueryRow(ctx, `
UPDATE approvals SET status=$2, decision=$3, resolved_at=now()
WHERE approval_id=$1 AND status='pending'
RETURNING thread_id, session_id, tenant`, id, status, decision).Scan(&threadID, &sessionID, &tenant)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("approval is not pending")
	}
	return map[string]any{
		"approval_id": id, "thread_id": threadID, "session_id": sessionID,
		"tenant": tenant, "decision": decision, "status": status,
	}, err
}

func (s *Store) ApprovalApproved(ctx context.Context, id, sessionID string) bool {
	var status string
	err := s.pool.QueryRow(ctx,
		`SELECT status FROM approvals WHERE approval_id=$1 AND session_id=$2`, id, sessionID).Scan(&status)
	return err == nil && status == "approved"
}

// RecordIssuance registers an issued SVID serial so it can be revoked later.
func (s *Store) RecordIssuance(ctx context.Context, serial, spiffeID string, expires time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO svid_issuance(serial, spiffe_id, expires_at) VALUES($1,$2,$3)
		 ON CONFLICT (serial) DO NOTHING`, serial, spiffeID, expires)
	return err
}

// RevokeSPIFFE revokes every unexpired certificate of a workload identity.
func (s *Store) RevokeSPIFFE(ctx context.Context, spiffeID, reason string) ([]string, error) {
	_, err := s.pool.Exec(ctx, `
INSERT INTO svid_revoked_identities(spiffe_id, reason) VALUES($1,$2)
ON CONFLICT (spiffe_id) DO UPDATE SET reason=EXCLUDED.reason, revoked_at=now()`, spiffeID, reason)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
INSERT INTO svid_revocations(serial, spiffe_id, reason)
SELECT serial, spiffe_id, $2 FROM svid_issuance
WHERE spiffe_id=$1 AND expires_at > now()
ON CONFLICT (serial) DO NOTHING
RETURNING serial`, spiffeID, reason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var serial string
		if err := rows.Scan(&serial); err != nil {
			return nil, err
		}
		out = append(out, serial)
	}
	return out, rows.Err()
}

// IdentityRevoked reports whether new SVID issuance is blocked for a role.
func (s *Store) IdentityRevoked(ctx context.Context, spiffeID string) bool {
	var count int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM svid_revoked_identities WHERE spiffe_id=$1`, spiffeID).Scan(&count)
	return err == nil && count > 0
}

func (s *Store) UnrevokeSPIFFE(ctx context.Context, spiffeID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM svid_revoked_identities WHERE spiffe_id=$1`, spiffeID)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM svid_revocations WHERE spiffe_id=$1`, spiffeID)
	return err
}

func (s *Store) RevokedSerials(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT r.serial FROM svid_revocations r
		 JOIN svid_issuance i ON i.serial=r.serial
		 WHERE i.expires_at > now()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var serial string
		if err := rows.Scan(&serial); err != nil {
			return nil, err
		}
		out = append(out, serial)
	}
	return out, rows.Err()
}

// AuditChain returns the head of the tamper-evident audit hash chain.
func (s *Store) AuditChain(ctx context.Context) (map[string]any, error) {
	var count int64
	var head string
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events`).Scan(&count)
	err := s.pool.QueryRow(ctx, `SELECT hash FROM audit_events ORDER BY seq DESC LIMIT 1`).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		head = ""
		err = nil
	}
	return map[string]any{"events": count, "head_hash": head}, err
}
