package compute

import (
	"compute-pool/internal/poolconf"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// DefaultPaths returns the default Unix socket and SQLite WAL database paths.
func DefaultPaths() (sockPath, dbPath string) {
	home, _ := os.UserHomeDir()
	stateDir := filepath.Join(home, ".local", "state", "computed")
	sockPath = os.Getenv("COMPUTED_SOCK")
	if sockPath == "" {
		sockPath = filepath.Join(stateDir, "computed.sock")
	}
	dbPath = os.Getenv("COMPUTED_DB")
	if dbPath == "" {
		dbPath = filepath.Join(stateDir, "computed.sqlite")
	}
	return sockPath, dbPath
}

// NodeState mirrors the approved nodes.state column.
const (
	NodeReady    = "ready"
	NodeDraining = "draining"
	NodeDown     = "down"
)

// JobStatus mirrors the approved jobs.status column.
const (
	JobQueued       = "queued"
	JobProvisioning = "provisioning"
	JobRunning      = "running"
	JobDone         = "done"
	JobFailed       = "failed"
	JobLost         = "lost"
)

// Priority values.
const (
	PrioHigh       = "high"
	PrioNormal     = "normal"
	PrioBackground = "background"
)

func NormalizePriority(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "high", "urgent":
		return PrioHigh
	case "background", "bg", "low":
		return PrioBackground
	default:
		return PrioNormal
	}
}

func PriorityRank(p string) int {
	switch NormalizePriority(p) {
	case PrioHigh:
		return 0
	case PrioNormal:
		return 1
	default:
		return 2
	}
}

// NodeSpec defines static hardware and scheduling limits for one machine.
type NodeSpec struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	Kind          string   `json:"kind"` // server, pc, mac, colab-cpu, colab-gpu
	Features      []string `json:"features"`
	CPUsTotal     int      `json:"cpus_total"`
	RAMGBTotal    float64  `json:"ram_gb_total"`
	VRAMGBTotal   float64  `json:"vram_gb_total"`
	VRAMBudgetGB  float64  `json:"vram_budget_gb"`
	MaxSlots      int      `json:"max_slots"`
	DefaultThread int      `json:"default_threads"`
	UnitsPerHour  float64  `json:"units_per_hour"`
}

// DefaultNodeSpecs is an example pool: a home server, a PC, a MacBook, two Colab CPU machines and one Colab GPU. Describe your
// own in nodes.json (see LoadNodeSpecs). The IDs are fixed, because the placement rules refer to them.
func DefaultNodeSpecs() []NodeSpec {
	return []NodeSpec{
		{
			ID: "server", Label: "Home server", Kind: "server",
			Features:  []string{"local", "linux", "docker", "go", "cargo", "node", "python", "private"},
			CPUsTotal: 12, RAMGBTotal: 15, VRAMGBTotal: 0, VRAMBudgetGB: 0,
			MaxSlots: 3, DefaultThread: 4, UnitsPerHour: 0,
		},
		{
			ID: "pc", Label: "PC", Kind: "pc",
			Features:  []string{"pc", "windows", "wsl", "pictures", "gpu", "gpu-amd", "linux", "node", "python", "playwright", "ffmpeg", "whisper", "private"},
			CPUsTotal: 10, RAMGBTotal: 32, VRAMGBTotal: 8, VRAMBudgetGB: 7,
			MaxSlots: 1, DefaultThread: 10, UnitsPerHour: 0,
		},
		{
			ID: "mac", Label: "MacBook Pro", Kind: "mac",
			Features:  []string{"mac", "macos", "xcode", "pictures", "swift", "ios", "gpu", "metal", "node", "python", "playwright", "ffmpeg", "whisper", "private"},
			CPUsTotal: 10, RAMGBTotal: 32, VRAMGBTotal: 16, VRAMBudgetGB: 12,
			MaxSlots: 2, DefaultThread: 8, UnitsPerHour: 0, // two shared jobs of 4 threads (effectiveCPUs), or one Xcode build
		},
		{
			ID: "pool-cpu-1", Label: "Colab CPU", Kind: "colab-cpu",
			Features:  []string{"colab", "cpu", "linux", "node", "playwright", "python", "cloud"},
			CPUsTotal: 8, RAMGBTotal: 50, VRAMGBTotal: 0, VRAMBudgetGB: 0,
			MaxSlots: 6, DefaultThread: 4, UnitsPerHour: 0.26,
		},
		{
			ID: "pool-cpu2-1", Label: "Colab CPU 2", Kind: "colab-cpu",
			Features:  []string{"colab", "cpu", "linux", "node", "playwright", "python", "cloud"},
			CPUsTotal: 8, RAMGBTotal: 50, VRAMGBTotal: 0, VRAMBudgetGB: 0,
			MaxSlots: 6, DefaultThread: 4, UnitsPerHour: 0.26,
		},
		// The one Colab GPU. The account holds one at a time and colab-run --gpu uses whichever is up (L4 first,
		// never a T4), so a second GPU entry here would book the same machine twice.
		{
			ID: "pool-l4-1", Label: "Colab L4 GPU", Kind: "colab-gpu",
			Features:  []string{"colab", "gpu", "cuda", "linux", "blender", "node", "playwright", "python", "cloud"},
			CPUsTotal: 12, RAMGBTotal: 52, VRAMGBTotal: 24, VRAMBudgetGB: 21,
			MaxSlots: 5, DefaultThread: 4, UnitsPerHour: 2.73,
		},
	}
}

// LoadNodeSpecs reads the pool from COMPUTE_NODES_FILE (default ~/.config/compute-pool/nodes.json): a JSON list with the
// fields of NodeSpec. A machine left out of the list is not used. Without the file it is DefaultNodeSpecs.
func LoadNodeSpecs() ([]NodeSpec, error) {
	path := poolconf.Get("COMPUTE_NODES_FILE", filepath.Join(poolconf.Dir(), "nodes.json"))
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return DefaultNodeSpecs(), nil
	} else if err != nil {
		return nil, err
	}
	var specs []NodeSpec
	if err := json.Unmarshal(raw, &specs); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	known := map[string]bool{}
	for _, sp := range DefaultNodeSpecs() {
		known[sp.ID] = true
	}
	for _, sp := range specs {
		if !known[sp.ID] {
			return nil, fmt.Errorf("%s: unknown machine id %q", path, sp.ID)
		}
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("%s: no machines", path)
	}
	return specs, nil
}

// CanonicalNode maps old names for the Colab GPU onto the one GPU entry, so `--on colab-gpu` works.
func CanonicalNode(id string) string {
	switch id {
	case "pool-t4-1", "colab-gpu":
		return "pool-l4-1"
	}
	return id
}

// NodeLive holds live health telemetry held by computed's health loop.
type NodeLive struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Kind         string   `json:"kind"`
	State        string   `json:"state"`
	Reason       string   `json:"reason,omitempty"`
	Features     []string `json:"features"`
	CPUsTotal    int      `json:"cpus_total"`
	CPUsUsed     int      `json:"cpus_used"`
	VMCPUs       int      `json:"vm_cpus,omitempty"`
	VMName       string   `json:"vm_name,omitempty"`
	RAMGBTotal   float64  `json:"ram_gb_total"`
	RAMGBFree    float64  `json:"ram_gb_free,omitempty"`
	VRAMGBTotal  float64  `json:"vram_gb_total"`
	VRAMGBBudget float64  `json:"vram_gb_budget"`
	VRAMGBUsed   float64  `json:"vram_gb_used"`
	VRAMGBFree   *float64 `json:"vram_gb_free,omitempty"` // nil when no live nvidia-smi reading
	SlotsTotal   int      `json:"slots_total"`
	SlotsUsed    int      `json:"slots_used"`
	Load1        *float64 `json:"load1,omitempty"`
	Online       *bool    `json:"online,omitempty"`
	Warm         bool     `json:"warm,omitempty"`
	Gaming       bool     `json:"gaming,omitempty"`
	OnBattery    bool     `json:"on_battery,omitempty"`
	CPUPct       int      `json:"cpu_pct,omitempty"` // the PC reports this instead of a load figure
	CooldownTil  float64  `json:"cooldown_until,omitempty"`
	UpdatedAt    float64  `json:"updated_at"`
}

// JobRecord matches the approved SQLite jobs table.
type JobRecord struct {
	ID         int64    `json:"id"`
	Project    string   `json:"project"`
	Caller     string   `json:"caller"`
	Priority   string   `json:"priority"`
	NodeID     string   `json:"node_id,omitempty"`
	Status     string   `json:"status"`
	ReqCPUs    int      `json:"req_cpus"`
	ReqVRAMGB  float64  `json:"req_vram_gb"`
	PeakRAMMB  *int     `json:"peak_ram_mb,omitempty"`
	PeakVRAMMB *int     `json:"peak_vram_mb,omitempty"`
	QueuedAt   float64  `json:"queued_at"`
	StartedAt  *float64 `json:"started_at,omitempty"`
	EndedAt    *float64 `json:"ended_at,omitempty"`
	ExitCode   *int     `json:"exit_code,omitempty"`
	EstUnits   *float64 `json:"est_units,omitempty"`
	PID        int      `json:"pid,omitempty"` // live jobs only
}

// LearnedLimit matches the approved SQLite learned_limits table.
type LearnedLimit struct {
	Key         string  `json:"key"`
	VRAMFloorGB float64 `json:"vram_floor_gb"`
	MaxRunS     int     `json:"max_run_s"`
	UpdatedAt   float64 `json:"updated_at"`
}

// RepoConfig is the optional .compute.json per repository.
type RepoConfig struct {
	Project       string   `json:"project"`
	Privacy       string   `json:"privacy"` // "cloud-ok" or "local-only"
	DefaultVRAMGB float64  `json:"default_vram_gb"`
	Toolchains    []string `json:"toolchains"`
	Root          string   `json:"-"`
}

// LoadRepoConfig walks up from dir (stopping at git root or home) looking for .compute.json.
func LoadRepoConfig(dir string) RepoConfig {
	var cfg RepoConfig
	abs, err := filepath.Abs(dir)
	if err != nil {
		return cfg
	}
	home, _ := os.UserHomeDir()
	cur := abs
	for {
		cand := filepath.Join(cur, ".compute.json")
		if raw, err := os.ReadFile(cand); err == nil {
			if json.Unmarshal(raw, &cfg) == nil {
				cfg.Root = cur
				return cfg
			}
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			cfg.Root = cur
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur || cur == home || cur == "/" {
			break
		}
		cur = parent
	}
	return cfg
}

// PrivateDirs are folder names whose jobs never leave your own machines. Add yours with COMPUTE_PRIVATE_DIRS=name1,name2.
var PrivateDirs = append([]string{"private", "personal", "finance", "health"}, poolconf.List("COMPUTE_PRIVATE_DIRS")...)

func anyOf(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = regexp.QuoteMeta(strings.ToLower(n))
	}
	return strings.Join(out, "|")
}

// Privacy denylist: these paths may NEVER go to cloud compute, even if a .compute.json or flag claims cloud-ok.
var privatePathRe = regexp.MustCompile(`(?i)(?:^|/)(?:` + anyOf(PrivateDirs) + `|secrets|\.ssh|\.aws|\.gnupg|\.config)(?:/|$)`)
var privateArgRe = regexp.MustCompile(`(?i)(?:\.env(?:\.|$)|\.(?:pem|key|p12|pfx)\b|credentials\.json|id_rsa|id_ed25519)`)

// FullPaths resolves the files a job uploads, following links, so the private check sees where they really are.
func FullPaths(cwd string, paths []string) []string {
	var out []string
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		out = append(out, p)
		if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
			out = append(out, real)
		}
	}
	return out
}

// IsPrivatePathOrCmd returns true if cwd or args touch sensitive/personal folders or secrets.
func IsPrivatePathOrCmd(cwd string, args []string) (bool, string) {
	clean := filepath.Clean(cwd)
	if privatePathRe.MatchString(clean) {
		return true, "private folder (" + filepath.Base(clean) + ")"
	}
	home, _ := os.UserHomeDir()
	for _, a := range args {
		if filepath.IsAbs(a) && (a == home || strings.HasPrefix(home, strings.TrimSuffix(a, "/")+"/")) {
			return true, "the whole home folder"
		}
		if privatePathRe.MatchString(a) {
			return true, "private path in command"
		}
		if privateArgRe.MatchString(a) {
			return true, "secret or .env reference in command"
		}
	}
	return false, ""
}

// ResolvePrivacy enforces hardcoded guardrails first, then explicit flag, then .compute.json.
func ResolvePrivacy(cwd string, args []string, flagPrivacy string, cfg RepoConfig) (string, string) {
	if priv, why := IsPrivatePathOrCmd(cwd, args); priv {
		return "local-only", why
	}
	if strings.EqualFold(flagPrivacy, "local-only") || strings.EqualFold(flagPrivacy, "local") {
		return "local-only", "requested local-only"
	}
	if strings.EqualFold(cfg.Privacy, "local-only") || strings.EqualFold(cfg.Privacy, "local") {
		return "local-only", ".compute.json"
	}
	if strings.EqualFold(flagPrivacy, "cloud-ok") || strings.EqualFold(cfg.Privacy, "cloud-ok") {
		return "cloud-ok", ""
	}
	// Default: git repos outside private folders are cloud-ok (only tracked git files sync).
	if InGitRepo(cwd) {
		return "cloud-ok", ""
	}
	return "local-only", "not a git repo"
}

// InGitRepo returns true when dir is inside a git working tree.
func InGitRepo(dir string) bool {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// projectGroups makes several folders count as one project, so ten worktrees of one repo don't take ten shares of the pool.
// COMPUTE_PROJECT_GROUPS="ml-project=ml-,train-;my-app=my-app-": a folder that is the name or starts with a prefix.
var projectGroups = poolconf.Groups("COMPUTE_PROJECT_GROUPS")

// DetectProject resolves project name from flag -> .compute.json -> path conventions.
func DetectProject(cwd, flagProject string, cfg RepoConfig) string {
	p := strings.TrimSpace(flagProject)
	if p == "" {
		p = strings.TrimSpace(cfg.Project)
	}
	if p == "" {
		clean := filepath.Clean(cwd)
		switch {
		case cfg.Root != "":
			p = filepath.Base(cfg.Root)
		default:
			p = filepath.Base(clean)
		}
	}
	low := strings.ToLower(p)
	for _, g := range projectGroups {
		if low == strings.ToLower(g.Name) || slices.ContainsFunc(g.Prefixes, func(pre string) bool { return strings.HasPrefix(low, pre) }) {
			return g.Name
		}
	}
	if p == "" || p == "." || p == "/" {
		return "misc"
	}
	return p
}

// DetectKind produces a safe, short job kind label without storing full private commands.
func DetectKind(args []string) string {
	joined := strings.ToLower(strings.Join(args, " "))
	switch {
	case strings.Contains(joined, "ci.sh") || strings.Contains(joined, "ci.mjs"):
		return "app-checks"
	case strings.Contains(joined, "knip"):
		return "knip"
	case strings.Contains(joined, "i18n:check"):
		return "i18n-check"
	case strings.Contains(joined, "xcodebuild") || strings.Contains(joined, "swift build"):
		return "xcode-build"
	case strings.Contains(joined, "swift test") || strings.Contains(joined, "simctl"):
		return "ios-test"
	case strings.Contains(joined, "playwright") || strings.Contains(joined, "browser.test"):
		return "browser-test"
	case strings.Contains(joined, "blender"):
		return "blender"
	case strings.Contains(joined, "whisper"):
		return "whisper"
	case strings.Contains(joined, "ffmpeg"):
		return "ffmpeg"
	case strings.Contains(joined, "typecheck") || strings.Contains(joined, "type-check") || strings.Contains(joined, "tsc") || strings.Contains(joined, "tsgo") || strings.Contains(joined, "tsrs"):
		return "typecheck"
	case strings.Contains(joined, "oxlint") || strings.Contains(joined, "eslint") || strings.Contains(joined, "biome") || strings.Contains(joined, "lint"):
		return "lint"
	case strings.Contains(joined, "vitest") || strings.Contains(joined, "vp test") || strings.Contains(joined, "go test") || strings.Contains(joined, "pytest") || strings.Contains(joined, "cargo test") || strings.Contains(joined, " test"):
		return "tests"
	case strings.Contains(joined, "vp check") || strings.Contains(joined, "pnpm check") || strings.Contains(joined, "run check"):
		return "check"
	case strings.Contains(joined, "docker "):
		return "docker"
	case strings.Contains(joined, "build") || strings.Contains(joined, "expo export"):
		return "build"
	default:
		if len(args) > 0 {
			base := filepath.Base(args[0])
			if len(base) <= 24 {
				return base
			}
		}
		return "job"
	}
}

// LocalOnlyToolchain returns true if the command needs a toolchain only available locally
// (docker, go, cargo) or headed display.
func LocalOnlyToolchain(args []string) (bool, string) {
	joined := strings.ToLower(strings.Join(args, " "))
	for _, tok := range []string{"docker ", "go test", "go build", "go vet", "cargo test", "cargo build", "cargo check", "cargo clippy"} {
		if strings.Contains(joined, tok) {
			return true, strings.TrimSpace(tok)
		}
	}
	if strings.Contains(joined, "--headed") {
		return true, "headed browser"
	}
	return false, ""
}

// ServerBatchGuard checks whether a `compute server` invocation is actually a heavy
// Python/Blender/ffmpeg/Whisper batch workload that should not camp on the home server:
//   - "redirect-colab": self-contained cloud-safe git repo job -> route to Colab CPU automatically.
//   - "cap-local": references paths outside a git repo (so blind Colab upload would miss inputs) ->
//     warn loudly and apply a 20-minute wall-clock cap unless --timeout or --force-local was given.
//   - "": genuine local build/service/private job -> allow on server as usual.
func ServerBatchGuard(cwd string, args []string, cfg RepoConfig, inGit bool) (action string, why string) {
	if len(args) == 0 {
		return "", ""
	}
	if priv, _ := IsPrivatePathOrCmd(cwd, args); priv {
		return "", ""
	}
	if strings.EqualFold(cfg.Privacy, "local-only") || strings.EqualFold(cfg.Privacy, "local") {
		return "", ""
	}
	// Skip leading env/wrapper tokens to inspect the actual executable.
	prog := ""
	for _, a := range args {
		if strings.Contains(a, "=") && !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "/") {
			continue
		}
		base := strings.ToLower(filepath.Base(a))
		if base == "env" || base == "nice" || base == "ionice" || base == "time" || base == "stdbuf" {
			continue
		}
		prog = base
		break
	}
	isHeavyBatch := prog == "python" || prog == "python3" || strings.HasPrefix(prog, "python3.") ||
		prog == "blender" || prog == "ffmpeg" || prog == "whisper" || prog == "whisper-cli"
	if !isHeavyBatch {
		return "", ""
	}
	joined := strings.ToLower(strings.Join(args, " "))
	// Short syntax/version probes or localhost service checks are fine on server.
	if strings.Contains(joined, "localhost") || strings.Contains(joined, "127.0.0.1") ||
		strings.Contains(joined, " --version") || strings.Contains(joined, " -v") || strings.Contains(joined, "py_compile") {
		return "", ""
	}
	// Only auto-redirect to Colab CPU if inside a git repo AND no argument points to an absolute
	// path outside the repo root (otherwise Colab would be missing those local files).
	if inGit && cfg.Root != "" && (prog == "python" || prog == "python3" || strings.HasPrefix(prog, "python3.")) {
		rootPrefix := filepath.Clean(cfg.Root) + string(filepath.Separator)
		hasExternalPath := false
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "/") && a != cfg.Root && !strings.HasPrefix(a, rootPrefix) &&
				!strings.HasPrefix(a, "/usr/") && !strings.HasPrefix(a, "/bin/") {
				hasExternalPath = true
				break
			}
		}
		if !hasExternalPath {
			return "redirect-colab", prog + " batch job inside cloud-safe git repo"
		}
	}
	return "cap-local", prog + " batch job on home server"
}

// Protocol messages (line-delimited JSON over Unix socket).

type Request struct {
	Op          string   `json:"op"`
	Project     string   `json:"project,omitempty"`
	Caller      string   `json:"caller,omitempty"`
	Key         string   `json:"key,omitempty"`
	Priority    string   `json:"priority,omitempty"`
	CPUs        int      `json:"cpus,omitempty"`
	VRAMGB      float64  `json:"vram_gb,omitempty"`
	Needs       []string `json:"needs,omitempty"`
	Privacy     string   `json:"privacy,omitempty"`
	AllowSpill  bool     `json:"allow_spill,omitempty"`
	NodeHint    string   `json:"node_hint,omitempty"`
	Exclude     []string `json:"exclude,omitempty"`
	PreferCloud bool     `json:"prefer_cloud,omitempty"`
	DryRun      bool     `json:"dry_run,omitempty"`
	HomeOK      bool     `json:"home_ok,omitempty"` // the PC or MacBook can run it as is (see HomeEligible)
	Exact       bool     `json:"exact,omitempty"`   // --exact: only the machine named with --on
	PID         int      `json:"pid,omitempty"`     // the compute command that asked
	Either      bool     `json:"either,omitempty"`  // runs on a GPU (vram_gb) or, slower, on processors
	Items       int      `json:"items,omitempty"`   // how many things this job works through, to learn its speed per machine
	TimeoutMin  int      `json:"timeout_min,omitempty"`
	MacShared   bool     `json:"mac_shared,omitempty"` // a browser job for the Mac, which may share it (see IsMacBrowser)
	MacLight    bool     `json:"mac_light,omitempty"`  // a light job for the Mac, like a sound recording (see IsMacLight)
	JobID       int64    `json:"job_id,omitempty"`     // op overdue
	Heavy       bool     `json:"heavy,omitempty"`      // number crunching that keeps every core it gets busy (see IsHeavy)

	// Lifecycle updates on an active lease socket
	Status     string  `json:"status,omitempty"`
	ExitCode   int     `json:"exit_code,omitempty"`
	PeakRAMMB  int     `json:"peak_ram_mb,omitempty"`
	PeakVRAMMB int     `json:"peak_vram_mb,omitempty"`
	EstUnits   float64 `json:"est_units,omitempty"`

	// Control ops
	Node   string `json:"node,omitempty"`
	State  string `json:"state,omitempty"`
	Reason string `json:"reason,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type Response struct {
	OK              bool              `json:"ok,omitempty"`
	Error           string            `json:"error,omitempty"`
	Event           string            `json:"event,omitempty"` // queued, assigned, done, error
	JobID           int64             `json:"job_id,omitempty"`
	Node            string            `json:"node,omitempty"`
	NodeKind        string            `json:"node_kind,omitempty"`
	CPUs            int               `json:"cpus,omitempty"`
	VRAMGB          float64           `json:"vram_gb,omitempty"`
	EffectiveVRAMGB float64           `json:"effective_vram_gb,omitempty"`
	LearnedFloorGB  float64           `json:"learned_floor_gb,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	Reason          string            `json:"reason,omitempty"`
	VRAMWarning     string            `json:"vram_warning,omitempty"`
	PID             int               `json:"pid,omitempty"`
	Version         string            `json:"version,omitempty"`

	// Status / history / limits payloads
	Nodes   []NodeLive     `json:"nodes,omitempty"`
	Running []JobRecord    `json:"running,omitempty"`
	Queued  []JobRecord    `json:"queued,omitempty"`
	Recent  []JobRecord    `json:"recent,omitempty"`
	Limits  []LearnedLimit `json:"limits,omitempty"`
}
