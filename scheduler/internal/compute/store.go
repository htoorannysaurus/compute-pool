package compute

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"compute-pool/internal/sqlite"
)

const schemaSQL = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA busy_timeout = 5000;

CREATE TABLE IF NOT EXISTS nodes (
  id            TEXT PRIMARY KEY,
  state         TEXT NOT NULL,
  reason        TEXT,
  features      TEXT NOT NULL,
  cpus_total    INTEGER NOT NULL,
  ram_gb_total  REAL NOT NULL,
  vram_gb_total REAL NOT NULL DEFAULT 0,
  updated_at    REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS jobs (
  id            INTEGER PRIMARY KEY,
  project       TEXT NOT NULL,
  caller        TEXT NOT NULL,
  priority      TEXT NOT NULL,
  node_id       TEXT,
  status        TEXT NOT NULL,
  req_cpus      INTEGER NOT NULL DEFAULT 1,
  req_vram_gb   REAL NOT NULL DEFAULT 0,
  peak_ram_mb   INTEGER,
  peak_vram_mb  INTEGER,
  queued_at     REAL NOT NULL,
  started_at    REAL,
  ended_at      REAL,
  exit_code     INTEGER,
  est_units     REAL
);

CREATE INDEX IF NOT EXISTS idx_jobs_status ON jobs(status);
CREATE INDEX IF NOT EXISTS idx_jobs_queued_at ON jobs(queued_at DESC);

CREATE TABLE IF NOT EXISTS learned_limits (
  key           TEXT PRIMARY KEY,
  vram_floor_gb REAL NOT NULL DEFAULT 0,
  max_run_s     INTEGER NOT NULL DEFAULT 0,
  updated_at    REAL NOT NULL
);

-- Job kinds that failed on a home machine and then worked on Colab, so they stay off that machine for a while.
CREATE TABLE IF NOT EXISTS home_skips (
  key    TEXT NOT NULL,
  node   TEXT NOT NULL,
  until  REAL NOT NULL,
  PRIMARY KEY (key, node)
);

-- How long one item of a job kind takes on each machine (--items), so a job that runs on either kind of machine
-- only goes where it finishes in time.
CREATE TABLE IF NOT EXISTS speeds (
  key        TEXT NOT NULL,
  node       TEXT NOT NULL,
  item_s     REAL NOT NULL,
  updated_at REAL NOT NULL,
  PRIMARY KEY (key, node)
);
`

// Store owns the SQLite WAL database with mutex-serialized writes.
type Store struct {
	mu   sync.Mutex
	conn *sqlite.Conn
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	conn, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	if err := conn.Exec(schemaSQL); err != nil {
		conn.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &Store{conn: conn}, nil
}

func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// SeedNodes ensures every known node has a row in the nodes table.
func (s *Store) SeedNodes(specs []NodeSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := nowSec()
	return s.conn.Tx(func() error {
		for _, sp := range specs {
			feat, _ := json.Marshal(sp.Features)
			err := s.conn.Exec(
				`INSERT INTO nodes (id, state, reason, features, cpus_total, ram_gb_total, vram_gb_total, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(id) DO UPDATE SET
				   features = excluded.features,
				   cpus_total = excluded.cpus_total,
				   ram_gb_total = excluded.ram_gb_total,
				   vram_gb_total = excluded.vram_gb_total`,
				sp.ID, NodeReady, "", string(feat), sp.CPUsTotal, sp.RAMGBTotal, sp.VRAMGBTotal, now,
			)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) UpdateNodeState(id, state, reason string, updatedAt float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(
		`UPDATE nodes SET state = ?, reason = ?, updated_at = ? WHERE id = ?`,
		state, reason, updatedAt, id,
	)
}

// RecordSpeed learns the seconds per item from a run. A run cut off by its limit only says "at least this slow".
func (s *Store) RecordSpeed(key, node string, itemS float64, cutOff bool) error {
	if key == "" || node == "" || itemS <= 0 {
		return nil
	}
	old := s.Speeds(key)[node]
	switch {
	case cutOff:
		itemS = max(old, itemS*1.5)
	case old > 0:
		itemS = (old + itemS) / 2
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(`INSERT INTO speeds (key, node, item_s, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(key, node) DO UPDATE SET item_s = excluded.item_s, updated_at = excluded.updated_at`, key, node, itemS, nowSec())
}

// ServerPeakMB is the most memory one run of this project and caller used on the server in the last 7 days (0 if none).
func (s *Store) ServerPeakMB(project, caller string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	peak := 0
	_ = s.conn.Each(`SELECT COALESCE(MAX(peak_ram_mb), 0) FROM jobs WHERE project = ? AND caller = ? AND node_id = 'server'
		AND COALESCE(ended_at, queued_at) > ?`, []any{project, caller, nowSec() - 7*86400}, func(r sqlite.Row) {
		peak = int(r.Float(0))
	})
	return peak
}

// Speeds returns the learned seconds per item of a job kind, per machine.
func (s *Store) Speeds(key string) map[string]float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]float64{}
	_ = s.conn.Each(`SELECT node, item_s FROM speeds WHERE key = ?`, []any{key}, func(r sqlite.Row) {
		out[r.Str(0)] = r.Float(1)
	})
	return out
}

// SkipHome keeps a job kind off one home machine until the given time.
func (s *Store) SkipHome(key, node string, until float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(`INSERT INTO home_skips (key, node, until) VALUES (?, ?, ?)
		ON CONFLICT(key, node) DO UPDATE SET until = excluded.until`, key, node, until)
}

// HomeSkips returns the home machines a job kind stays off now.
func (s *Store) HomeSkips(key string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	_ = s.conn.Each(`SELECT node FROM home_skips WHERE key = ? AND until > ?`, []any{key, nowSec()}, func(r sqlite.Row) {
		out[r.Str(0)] = true
	})
	return out
}

// ReapOrphanedActiveJobs marks any queued/provisioning/running rows left over from a
// previous daemon crash/restart as lost.
func (s *Store) ReapOrphanedActiveJobs() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(
		`UPDATE jobs SET status = ?, ended_at = ? WHERE status IN (?, ?, ?)`,
		JobLost, nowSec(), JobQueued, JobProvisioning, JobRunning,
	)
}

func (s *Store) CreateJob(project, caller, priority string, reqCPUs int, reqVRAMGB float64) (int64, float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := nowSec()
	if err := s.conn.Exec(
		`INSERT INTO jobs (project, caller, priority, status, req_cpus, req_vram_gb, queued_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		project, caller, NormalizePriority(priority), JobQueued, reqCPUs, reqVRAMGB, now,
	); err != nil {
		return 0, 0, err
	}
	row, err := s.conn.One(`SELECT last_insert_rowid()`)
	if err != nil || row == nil {
		return 0, 0, fmt.Errorf("read job id: %w", err)
	}
	return row.Int(0), now, nil
}

func (s *Store) AssignJob(id int64, nodeID string, cpus int, vramGB float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(
		`UPDATE jobs SET node_id = ?, status = ?, req_cpus = ?, req_vram_gb = ? WHERE id = ?`,
		nodeID, JobProvisioning, cpus, vramGB, id,
	)
}

func (s *Store) MarkRunning(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(
		`UPDATE jobs SET status = ?, started_at = COALESCE(started_at, ?) WHERE id = ?`,
		JobRunning, nowSec(), id,
	)
}

func (s *Store) UpdateTelemetry(id int64, peakRAMMB, peakVRAMMB int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(
		`UPDATE jobs SET
		   peak_ram_mb  = CASE WHEN ? > COALESCE(peak_ram_mb, 0) THEN ? ELSE peak_ram_mb END,
		   peak_vram_mb = CASE WHEN ? > COALESCE(peak_vram_mb, 0) THEN ? ELSE peak_vram_mb END
		 WHERE id = ?`,
		peakRAMMB, peakRAMMB, peakVRAMMB, peakVRAMMB, id,
	)
}

func (s *Store) FinishJob(id int64, status string, exitCode *int, peakRAMMB, peakVRAMMB *int, estUnits *float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ec, ram, vram, units any
	if exitCode != nil {
		ec = *exitCode
	}
	if peakRAMMB != nil && *peakRAMMB > 0 {
		ram = *peakRAMMB
	}
	if peakVRAMMB != nil && *peakVRAMMB > 0 {
		vram = *peakVRAMMB
	}
	if estUnits != nil && *estUnits > 0 {
		units = *estUnits
	}
	return s.conn.Exec(
		`UPDATE jobs SET
		   status = ?,
		   ended_at = ?,
		   exit_code = COALESCE(?, exit_code),
		   peak_ram_mb = CASE WHEN ? IS NOT NULL AND ? > COALESCE(peak_ram_mb, 0) THEN ? ELSE peak_ram_mb END,
		   peak_vram_mb = CASE WHEN ? IS NOT NULL AND ? > COALESCE(peak_vram_mb, 0) THEN ? ELSE peak_vram_mb END,
		   est_units = COALESCE(?, est_units)
		 WHERE id = ?`,
		status, nowSec(), ec, ram, ram, ram, vram, vram, vram, units, id,
	)
}

func (s *Store) GetLearnedLimit(key string) (*LearnedLimit, error) {
	if key == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.conn.One(
		`SELECT key, vram_floor_gb, max_run_s, updated_at FROM learned_limits WHERE key = ?`,
		key,
	)
	if err != nil || row == nil {
		return nil, err
	}
	return &LearnedLimit{
		Key:         row.Str(0),
		VRAMFloorGB: row.Float(1),
		MaxRunS:     int(row.Int(2)),
		UpdatedAt:   row.Float(3),
	}, nil
}

// RecordLearnedVRAM persists a new VRAM floor (rounded up to 0.5 GB with 10% headroom)
// whenever a GPU job exceeds its declared VRAM.
func (s *Store) RecordLearnedVRAM(key string, peakVRAMMB int) (float64, error) {
	if key == "" || peakVRAMMB <= 0 {
		return 0, nil
	}
	rawGB := (float64(peakVRAMMB) / 1024.0) * 1.10
	floorGB := math.Ceil(rawGB*2.0) / 2.0 // round up to nearest 0.5 GB
	if floorGB < 1.0 {
		floorGB = 1.0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.conn.Exec(
		`INSERT INTO learned_limits (key, vram_floor_gb, max_run_s, updated_at)
		 VALUES (?, ?, 0, ?)
		 ON CONFLICT(key) DO UPDATE SET
		   vram_floor_gb = CASE WHEN excluded.vram_floor_gb > learned_limits.vram_floor_gb THEN excluded.vram_floor_gb ELSE learned_limits.vram_floor_gb END,
		   updated_at = excluded.updated_at`,
		key, floorGB, nowSec(),
	)
	return floorGB, err
}

func (s *Store) RecordMaxRun(key string, runSec int) error {
	if key == "" || runSec <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Exec(
		`INSERT INTO learned_limits (key, vram_floor_gb, max_run_s, updated_at)
		 VALUES (?, 0, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET
		   max_run_s = CASE WHEN excluded.max_run_s > learned_limits.max_run_s THEN excluded.max_run_s ELSE learned_limits.max_run_s END,
		   updated_at = excluded.updated_at`,
		key, runSec, nowSec(),
	)
}

func (s *Store) ListLearnedLimits() ([]LearnedLimit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []LearnedLimit
	err := s.conn.Each(
		`SELECT key, vram_floor_gb, max_run_s, updated_at FROM learned_limits ORDER BY updated_at DESC`,
		nil,
		func(r sqlite.Row) {
			out = append(out, LearnedLimit{
				Key:         r.Str(0),
				VRAMFloorGB: r.Float(1),
				MaxRunS:     int(r.Int(2)),
				UpdatedAt:   r.Float(3),
			})
		},
	)
	return out, err
}

func (s *Store) RecentJobs(limit int) ([]JobRecord, error) {
	if limit <= 0 {
		limit = 30
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []JobRecord
	err := s.conn.Each(
		`SELECT id, project, caller, priority, COALESCE(node_id, ''), status, req_cpus, req_vram_gb,
		        peak_ram_mb, peak_vram_mb, queued_at, started_at, ended_at, exit_code, est_units
		 FROM jobs
		 WHERE status IN ('done', 'failed', 'lost')
		 ORDER BY COALESCE(ended_at, queued_at) DESC
		 LIMIT ?`,
		[]any{limit},
		func(r sqlite.Row) {
			out = append(out, scanJob(r))
		},
	)
	return out, err
}

func scanJob(r sqlite.Row) JobRecord {
	j := JobRecord{
		ID:        r.Int(0),
		Project:   r.Str(1),
		Caller:    r.Str(2),
		Priority:  r.Str(3),
		NodeID:    r.Str(4),
		Status:    r.Str(5),
		ReqCPUs:   int(r.Int(6)),
		ReqVRAMGB: r.Float(7),
		QueuedAt:  r.Float(10),
	}
	if r[8] != nil {
		v := int(r.Int(8))
		j.PeakRAMMB = &v
	}
	if r[9] != nil {
		v := int(r.Int(9))
		j.PeakVRAMMB = &v
	}
	if r[11] != nil {
		v := r.Float(11)
		j.StartedAt = &v
	}
	if r[12] != nil {
		v := r.Float(12)
		j.EndedAt = &v
	}
	if r[13] != nil {
		v := int(r.Int(13))
		j.ExitCode = &v
	}
	if r[14] != nil {
		v := r.Float(14)
		j.EstUnits = &v
	}
	return j
}
