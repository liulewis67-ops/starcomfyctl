package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/workflow"
)

// Job statuses defined by CLI Contract 1.0 section 6.2.
const (
	StatusPrepared   = "PREPARED"
	StatusSubmitting = "SUBMITTING"
	StatusStaged     = "STAGED"
	StatusAccepted   = "ACCEPTED"
	StatusPending    = "PENDING"
	StatusRunning    = "RUNNING"
	StatusCompleted  = "COMPLETED"
	StatusAvailable  = "AVAILABLE"
	StatusFailed     = "FAILED"
	StatusUnknown    = "UNKNOWN"
)

var (
	jobIDRe     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	requestIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidateJobID checks 32-char lowercase hex job_id format.
func ValidateJobID(id string) bool {
	return jobIDRe.MatchString(id)
}

// ValidateRequestID checks request_id syntax per Contract 1.0 section 2.7.
func ValidateRequestID(id string) bool {
	return requestIDRe.MatchString(id)
}

// GenerateJobID returns 16 random bytes encoded as 32 lowercase hex characters.
func GenerateJobID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apperr.New(apperr.CodeInternalError, "无法生成随机 job_id。").WithCause(err)
	}
	return hex.EncodeToString(b[:]), nil
}

// GenerateRequestID generates a CLI-assigned request_id when omitted by a human caller.
func GenerateRequestID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", apperr.New(apperr.CodeInternalError, "无法生成随机 request_id。").WithCause(err)
	}
	return "req-" + hex.EncodeToString(b[:]), nil
}

// GenerateRandomSeed draws a uniform integer in [0, MaxSeed].
func GenerateRandomSeed() (int64, error) {
	limit := big.NewInt(workflow.MaxSeed + 1)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return 0, apperr.New(apperr.CodeInternalError, "无法生成随机种子。").WithCause(err)
	}
	return n.Int64(), nil
}

// ProfileSnapshot stores non-secret profile binding frozen at submission time.
type ProfileSnapshot struct {
	Name    string `json:"name"`
	Backend string `json:"backend"`
	GPU     string `json:"gpu"`
	Target  string `json:"target"`
}

// RemoteOutputRef records a formal ComfyUI output artifact locator discovered from /history.
type RemoteOutputRef struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

func (r RemoteOutputRef) Locator() string {
	if r.Subfolder == "" {
		return r.Type + ":" + r.Filename
	}
	return r.Type + ":" + r.Subfolder + "/" + r.Filename
}

// JobRecord represents the persistent database state of a job.
type JobRecord struct {
	JobID           string
	RequestID       string
	IntentHash      string
	PlanHash        string
	Profile         string
	ProfileSnapshot ProfileSnapshot
	Backend         string
	Workflow        string
	Seed            *int64
	RemoteID        *string
	ClientID        *string
	Status          string
	MediaCount      int
	FailureCode     *string
	RemoteOutputs   []RemoteOutputRef
	CreatedAt       string
	UpdatedAt       string
}

// JobWire matches the Contract 1.0 section 5 `Job` JSON object.
type JobWire struct {
	JobID       string  `json:"job_id"`
	RequestID   string  `json:"request_id"`
	Profile     string  `json:"profile"`
	Backend     string  `json:"backend"`
	Workflow    string  `json:"workflow"`
	Status      string  `json:"status"`
	Seed        *int64  `json:"seed"`
	RemoteID    *string `json:"remote_id"`
	MediaCount  int     `json:"media_count"`
	NextAction  string  `json:"next_action"`
	FailureCode string  `json:"failure_code,omitempty"`
}

// NextActionFor derives Job.next_action per Contract 1.0 section 6.2.
func NextActionFor(status string, mediaCount int) string {
	switch status {
	case StatusPrepared, StatusSubmitting, StatusAccepted, StatusPending, StatusRunning:
		return apperr.ActionCheckStatus
	case StatusStaged:
		return apperr.ActionRunNotebook
	case StatusCompleted:
		if mediaCount > 0 {
			return apperr.ActionFetch
		}
		return apperr.ActionInspectOutput
	case StatusAvailable:
		return apperr.ActionFetch
	case StatusFailed:
		return apperr.ActionInspectFailure
	case StatusUnknown:
		return apperr.ActionReconcile
	default:
		return apperr.ActionReconcile
	}
}

// ToWire converts JobRecord into its JSON protocol representation and associated warnings.
func (j *JobRecord) ToWire(reused bool) (JobWire, []string) {
	w := JobWire{
		JobID:      j.JobID,
		RequestID:  j.RequestID,
		Profile:    j.Profile,
		Backend:    j.Backend,
		Workflow:   j.Workflow,
		Status:     j.Status,
		Seed:       j.Seed,
		RemoteID:   j.RemoteID,
		MediaCount: j.MediaCount,
		NextAction: NextActionFor(j.Status, j.MediaCount),
	}
	if j.Status == StatusFailed && j.FailureCode != nil && *j.FailureCode != "" {
		w.FailureCode = *j.FailureCode
	}
	warnings := make([]string, 0, 2)
	if reused {
		warnings = append(warnings, apperr.WarnRequestReused)
	}
	if j.Status == StatusCompleted && j.MediaCount == 0 {
		warnings = append(warnings, apperr.WarnNoOutput)
	}
	return w, warnings
}

// ArtifactRecord tracks a verified fetched local output file.
type ArtifactRecord struct {
	JobID         string
	RemoteLocator string
	Bytes         int64
	SHA256        string
	LocalPath     string
	FetchedAt     string
}

// IntentCanonical defines the exact fields hashed for request_id deduplication (Contract 1.0 section 6.1).
type IntentCanonical struct {
	ProfileTarget  string   `json:"profile_target"`
	ProfileBackend string   `json:"profile_backend"`
	ProfileGPU     string   `json:"profile_gpu"`
	Mode           string   `json:"mode"`             // "route" | "submit"
	Action         string   `json:"action,omitempty"` // generate | edit | video
	Model          string   `json:"model,omitempty"`
	Workflow       string   `json:"workflow,omitempty"`
	CustomDigest   string   `json:"custom_digest,omitempty"`
	Prompt         string   `json:"prompt"`
	ImageHashes    []string `json:"image_hashes"`
	HasNegative    bool     `json:"has_negative"`
	Negative       string   `json:"negative"`
	SeedSpec       string   `json:"seed_spec"` // "AUTO" or decimal int string
}

// HashIntent computes a deterministic 64-char SHA-256 hex digest of the creation intent.
func HashIntent(ic IntentCanonical) (string, error) {
	if ic.ImageHashes == nil {
		ic.ImageHashes = []string{}
	}
	b, err := json.Marshal(ic)
	if err != nil {
		return "", apperr.New(apperr.CodeInternalError, "计算意图摘要失败。").WithCause(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// ComputePlanHash hashes the finalized execution plan including resolved workflow digest and actual seed.
func ComputePlanHash(intentHash, workflowName, workflowDigest string, seed *int64) string {
	seedStr := "null"
	if seed != nil {
		seedStr = fmt.Sprintf("%d", *seed)
	}
	raw := fmt.Sprintf("%s|%s|%s|%s", intentHash, workflowName, workflowDigest, seedStr)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// Store wraps the local SQLite database.
type Store struct {
	db *sql.DB
}

// Open opens and migrates the local SQLite database with WAL, busy_timeout, and immediate transactions.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "无法创建本地数据库目录。").WithCause(err)
	}

	// Build file URI with immediate transaction lock and busy_timeout so concurrent OS processes queue cleanly.
	slashPath := filepath.ToSlash(dbPath)
	u := url.URL{
		Scheme: "file",
		Opaque: slashPath,
	}
	q := url.Values{}
	q.Set("_txlock", "immediate")
	q.Add("_pragma", "busy_timeout(15000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(1)")
	dsn := u.String() + "?" + q.Encode()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "无法初始化 SQLite 驱动。").WithCause(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db}
	if err := s.migrateWithRetry(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrateWithRetry(ctx context.Context) error {
	deadline := time.Now().Add(8 * time.Second)
	for {
		err := s.migrateOnce(ctx)
		if err == nil {
			return nil
		}
		if !isSQLiteBusy(err) || time.Now().After(deadline) {
			return apperr.New(apperr.CodeStoreError, "初始化或迁移本地 SQLite 数据库失败。").WithCause(err)
		}
		select {
		case <-ctx.Done():
			return apperr.New(apperr.CodeInterrupted, "操作已中断。").WithCause(ctx.Err())
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "busy")
}

func (s *Store) migrateOnce(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS migrations (
			schema_version INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS jobs (
			job_id TEXT PRIMARY KEY,
			request_id TEXT NOT NULL UNIQUE,
			intent_hash TEXT NOT NULL,
			plan_hash TEXT NOT NULL,
			profile_name TEXT NOT NULL,
			profile_snapshot TEXT NOT NULL,
			backend TEXT NOT NULL,
			workflow TEXT NOT NULL,
			seed INTEGER,
			remote_id TEXT,
			client_id TEXT,
			status TEXT NOT NULL,
			media_count INTEGER NOT NULL DEFAULT 0,
			failure_code TEXT,
			remote_outputs_json TEXT NOT NULL DEFAULT '[]',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_created ON jobs(created_at DESC, job_id DESC);`,
		`CREATE TABLE IF NOT EXISTS events (
			job_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			at TEXT NOT NULL,
			old_status TEXT NOT NULL,
			new_status TEXT NOT NULL,
			reason TEXT NOT NULL,
			PRIMARY KEY (job_id, seq),
			FOREIGN KEY (job_id) REFERENCES jobs(job_id)
		);`,
		`CREATE TABLE IF NOT EXISTS artifacts (
			job_id TEXT NOT NULL,
			remote_locator TEXT NOT NULL,
			bytes INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			local_path TEXT NOT NULL,
			fetched_at TEXT NOT NULL,
			PRIMARY KEY (job_id, remote_locator),
			FOREIGN KEY (job_id) REFERENCES jobs(job_id)
		);`,
		`INSERT OR IGNORE INTO migrations(schema_version, applied_at) VALUES (1, '` + nowUTC() + `');`,
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nowUTC() string {
	// Fixed-width 9-digit fractional seconds UTC ensures lexicographical ordering matches chronological ordering.
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// FindByRequestID checks if a request_id already exists before performing any remote probing.
func (s *Store) FindByRequestID(ctx context.Context, requestID string) (*JobRecord, error) {
	row := s.db.QueryRowContext(ctx, selectJobColumns+` WHERE request_id = ?`, requestID)
	rec, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "查询请求记录失败。").WithCause(err)
	}
	return rec, nil
}

// GetJob retrieves a job by its 32-hex job_id, returning JOB_NOT_FOUND (exit 9) when absent.
func (s *Store) GetJob(ctx context.Context, jobID string) (*JobRecord, error) {
	if !ValidateJobID(jobID) {
		return nil, apperr.New(apperr.CodeInvalidArgument, "job_id 格式非法，必须为 32 位小写十六进制字符串。")
	}
	row := s.db.QueryRowContext(ctx, selectJobColumns+` WHERE job_id = ?`, jobID)
	rec, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.New(apperr.CodeJobNotFound, fmt.Sprintf("未找到本地任务: %s", jobID))
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "读取任务记录失败。").WithCause(err)
	}
	return rec, nil
}

// ListJobs lists local jobs ordered by created_at DESC, job_id DESC, optionally filtered by exact request_id.
func (s *Store) ListJobs(ctx context.Context, requestID string, limit int) ([]*JobRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if requestID != "" {
		rows, err = s.db.QueryContext(ctx, selectJobColumns+` WHERE request_id = ? ORDER BY created_at DESC, job_id DESC LIMIT ?`, requestID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, selectJobColumns+` ORDER BY created_at DESC, job_id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "查询任务列表失败。").WithCause(err)
	}
	defer rows.Close()

	var items []*JobRecord
	for rows.Next() {
		rec, sErr := scanJobRow(rows)
		if sErr != nil {
			return nil, apperr.New(apperr.CodeStoreError, "解析任务记录失败。").WithCause(sErr)
		}
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "遍历任务列表失败。").WithCause(err)
	}
	return items, nil
}

// ClaimSubmissionInput provides parameters for atomic job registration and submission-right acquisition.
type ClaimSubmissionInput struct {
	RequestID       string
	IntentHash      string
	ProfileSnapshot ProfileSnapshot
	WorkflowName    string
	WorkflowDigest  string
	SupportsSeed    bool
	ExplicitSeed    *int64
}

// ClaimOrReuseSubmission atomically checks request_id inside an IMMEDIATE transaction.
// If absent, it allocates job_id, seed, and client_id once, records PREPARED -> SUBMITTING, and grants claimed=true.
// If present with the same intent_hash, it returns the existing snapshot with claimed=false.
// If present with a different intent_hash, it returns REQUEST_CONFLICT (exit 8).
func (s *Store) ClaimOrReuseSubmission(ctx context.Context, in ClaimSubmissionInput) (rec *JobRecord, claimed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, apperr.New(apperr.CodeStoreError, "开启本地事务失败。").WithCause(err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, selectJobColumns+` WHERE request_id = ?`, in.RequestID)
	existing, scanErr := scanJobRow(row)
	if scanErr == nil {
		if existing.IntentHash != in.IntentHash {
			return nil, false, apperr.New(apperr.CodeRequestConflict, "相同的 request_id 已绑定到不同的创作参数或目标环境。").WithJobID(existing.JobID)
		}
		return existing, false, nil
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		return nil, false, apperr.New(apperr.CodeStoreError, "核对请求去重记录失败。").WithCause(scanErr)
	}

	jobID, err := GenerateJobID()
	if err != nil {
		return nil, false, err
	}

	var frozenSeed *int64
	if in.SupportsSeed {
		if in.ExplicitSeed != nil {
			v := *in.ExplicitSeed
			frozenSeed = &v
		} else {
			v, sErr := GenerateRandomSeed()
			if sErr != nil {
				return nil, false, sErr
			}
			frozenSeed = &v
		}
	}

	var clientID *string
	if in.ProfileSnapshot.Backend == "http" {
		cid := uuid.NewString()
		clientID = &cid
	}

	snapBytes, err := json.Marshal(in.ProfileSnapshot)
	if err != nil {
		return nil, false, apperr.New(apperr.CodeInternalError, "序列化环境快照失败。").WithCause(err)
	}
	planHash := ComputePlanHash(in.IntentHash, in.WorkflowName, in.WorkflowDigest, frozenSeed)
	ts := nowUTC()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO jobs (
			job_id, request_id, intent_hash, plan_hash,
			profile_name, profile_snapshot, backend, workflow,
			seed, remote_id, client_id, status,
			media_count, failure_code, remote_outputs_json,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, 0, NULL, '[]', ?, ?)
	`,
		jobID, in.RequestID, in.IntentHash, planHash,
		in.ProfileSnapshot.Name, string(snapBytes), in.ProfileSnapshot.Backend, in.WorkflowName,
		frozenSeed, clientID, StatusSubmitting,
		ts, ts,
	)
	if err != nil {
		return nil, false, apperr.New(apperr.CodeStoreError, "写入本地任务记录失败。").WithCause(err)
	}

	if err := insertEventTx(ctx, tx, jobID, 1, ts, "", StatusPrepared, "job_registered"); err != nil {
		return nil, false, err
	}
	if err := insertEventTx(ctx, tx, jobID, 2, ts, StatusPrepared, StatusSubmitting, "submission_claimed"); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, apperr.New(apperr.CodeStoreError, "提交本地任务事务失败。").WithCause(err)
	}

	return &JobRecord{
		JobID:           jobID,
		RequestID:       in.RequestID,
		IntentHash:      in.IntentHash,
		PlanHash:        planHash,
		Profile:         in.ProfileSnapshot.Name,
		ProfileSnapshot: in.ProfileSnapshot,
		Backend:         in.ProfileSnapshot.Backend,
		Workflow:        in.WorkflowName,
		Seed:            frozenSeed,
		ClientID:        clientID,
		Status:          StatusSubmitting,
		MediaCount:      0,
		CreatedAt:       ts,
		UpdatedAt:       ts,
	}, true, nil
}

// StateUpdate describes an observed or post-submission job state transition.
type StateUpdate struct {
	NewStatus     string
	RemoteID      *string
	MediaCount    *int
	FailureCode   *string
	RemoteOutputs []RemoteOutputRef
	Reason        string
}

// UpdateJobState atomically updates a job's status and appends an audit event,
// enforcing terminal state protection (COMPLETED and FAILED never regress to queue/UNKNOWN).
func (s *Store) UpdateJobState(ctx context.Context, jobID string, upd StateUpdate) (*JobRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "开启状态更新事务失败。").WithCause(err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, selectJobColumns+` WHERE job_id = ?`, jobID)
	cur, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.New(apperr.CodeJobNotFound, fmt.Sprintf("未找到本地任务: %s", jobID))
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "读取待更新任务失败。").WithCause(err)
	}

	// Terminal HTTP states (COMPLETED, FAILED) must never regress due to expired server history.
	if (cur.Status == StatusCompleted || cur.Status == StatusFailed) && upd.NewStatus != cur.Status {
		return cur, nil
	}

	remoteID := cur.RemoteID
	if upd.RemoteID != nil && *upd.RemoteID != "" {
		v := *upd.RemoteID
		remoteID = &v
	}

	mediaCount := cur.MediaCount
	if upd.MediaCount != nil {
		mediaCount = *upd.MediaCount
	}

	failureCode := cur.FailureCode
	if upd.FailureCode != nil {
		v := *upd.FailureCode
		failureCode = &v
	} else if upd.NewStatus != StatusFailed {
		failureCode = nil
	}

	outputs := cur.RemoteOutputs
	if upd.RemoteOutputs != nil {
		outputs = upd.RemoteOutputs
	}
	outBytes, err := json.Marshal(outputs)
	if err != nil {
		return nil, apperr.New(apperr.CodeInternalError, "序列化输出引用失败。").WithCause(err)
	}

	ts := nowUTC()
	_, err = tx.ExecContext(ctx, `
		UPDATE jobs
		SET status = ?, remote_id = ?, media_count = ?, failure_code = ?, remote_outputs_json = ?, updated_at = ?
		WHERE job_id = ?
	`, upd.NewStatus, remoteID, mediaCount, failureCode, string(outBytes), ts, jobID)
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "更新任务状态失败。").WithCause(err)
	}

	if cur.Status != upd.NewStatus {
		var nextSeq int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM events WHERE job_id = ?`, jobID).Scan(&nextSeq); err != nil {
			return nil, apperr.New(apperr.CodeStoreError, "计算事件序号失败。").WithCause(err)
		}
		reason := upd.Reason
		if reason == "" {
			reason = "status_transition"
		}
		if err := insertEventTx(ctx, tx, jobID, nextSeq, ts, cur.Status, upd.NewStatus, reason); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "提交状态更新失败。").WithCause(err)
	}

	cur.Status = upd.NewStatus
	cur.RemoteID = remoteID
	cur.MediaCount = mediaCount
	cur.FailureCode = failureCode
	cur.RemoteOutputs = outputs
	cur.UpdatedAt = ts
	return cur, nil
}

// GetArtifact looks up a previously fetched artifact record by (job_id, remote_locator).
func (s *Store) GetArtifact(ctx context.Context, jobID, locator string) (*ArtifactRecord, error) {
	var rec ArtifactRecord
	err := s.db.QueryRowContext(ctx, `
		SELECT job_id, remote_locator, bytes, sha256, local_path, fetched_at
		FROM artifacts
		WHERE job_id = ? AND remote_locator = ?
	`, jobID, locator).Scan(&rec.JobID, &rec.RemoteLocator, &rec.Bytes, &rec.SHA256, &rec.LocalPath, &rec.FetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "读取本地成品记录失败。").WithCause(err)
	}
	return &rec, nil
}

// SaveArtifact upserts a verified local artifact record after atomic file publication.
func (s *Store) SaveArtifact(ctx context.Context, rec ArtifactRecord) error {
	if rec.FetchedAt == "" {
		rec.FetchedAt = nowUTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO artifacts (job_id, remote_locator, bytes, sha256, local_path, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id, remote_locator) DO UPDATE SET
			bytes = excluded.bytes,
			sha256 = excluded.sha256,
			local_path = excluded.local_path,
			fetched_at = excluded.fetched_at
	`, rec.JobID, rec.RemoteLocator, rec.Bytes, rec.SHA256, rec.LocalPath, rec.FetchedAt)
	if err != nil {
		return apperr.New(apperr.CodeStoreError, "保存本地成品记录失败。").WithCause(err)
	}
	return nil
}

func insertEventTx(ctx context.Context, tx *sql.Tx, jobID string, seq int, at, oldStatus, newStatus, reason string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO events (job_id, seq, at, old_status, new_status, reason)
		VALUES (?, ?, ?, ?, ?, ?)
	`, jobID, seq, at, oldStatus, newStatus, reason)
	if err != nil {
		return apperr.New(apperr.CodeStoreError, "记录任务状态事件失败。").WithCause(err)
	}
	return nil
}

const selectJobColumns = `
	SELECT
		job_id, request_id, intent_hash, plan_hash,
		profile_name, profile_snapshot, backend, workflow,
		seed, remote_id, client_id, status,
		media_count, failure_code, remote_outputs_json,
		created_at, updated_at
	FROM jobs`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanJobRow(rs rowScanner) (*JobRecord, error) {
	var (
		rec        JobRecord
		snapJSON   string
		seedVal    sql.NullInt64
		remoteVal  sql.NullString
		clientVal  sql.NullString
		failVal    sql.NullString
		outputsRaw string
	)
	err := rs.Scan(
		&rec.JobID, &rec.RequestID, &rec.IntentHash, &rec.PlanHash,
		&rec.Profile, &snapJSON, &rec.Backend, &rec.Workflow,
		&seedVal, &remoteVal, &clientVal, &rec.Status,
		&rec.MediaCount, &failVal, &outputsRaw,
		&rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if seedVal.Valid {
		v := seedVal.Int64
		rec.Seed = &v
	}
	if remoteVal.Valid {
		v := remoteVal.String
		rec.RemoteID = &v
	}
	if clientVal.Valid {
		v := clientVal.String
		rec.ClientID = &v
	}
	if failVal.Valid && failVal.String != "" {
		v := failVal.String
		rec.FailureCode = &v
	}
	if err := json.Unmarshal([]byte(snapJSON), &rec.ProfileSnapshot); err != nil {
		return nil, err
	}
	if outputsRaw != "" {
		_ = json.Unmarshal([]byte(outputsRaw), &rec.RemoteOutputs)
	}
	return &rec, nil
}
