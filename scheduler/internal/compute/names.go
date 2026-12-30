package compute

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// JobNote is what a job was, written down when it is submitted. The scheduler's own record keeps only a project and
// a kind, and a kind like "ssh" tells a reader nothing. The dashboard (dashboard/jobnames.py) turns it into plain words.
type JobNote struct {
	ID      int64    `json:"id"`
	At      int64    `json:"at"`
	Chat    string   `json:"chat,omitempty"`
	Label   string   `json:"label,omitempty"`
	Kind    string   `json:"kind,omitempty"` // only when given with --kind
	Cwd     string   `json:"cwd,omitempty"`
	Cmd     []string `json:"cmd,omitempty"`
	Private string   `json:"private,omitempty"` // a neutral word, like "Finance"; then nothing else is kept
}

const (
	noteCmdMax  = 1500
	noteFileMax = 2 << 20
)

var (
	// also as part of a longer name, like "my-finance-app"; config folders are left to IsPrivatePathOrCmd
	privateNameRe = regexp.MustCompile(`(?i)(?:^|[/_-])(` + anyOf(PrivateDirs) + `)(?:$|[/_.-])`)
	inHomeRe      = regexp.MustCompile("(?:~|\\$HOME|@HOME@)(/[^\\s'\"`;|&)]*)")
	splitWordsRe  = regexp.MustCompile(`[\s'";|&=]+`)
)

// PrivateName is the neutral word for a private folder this job comes from or reads ("Finance"), else "". When unsure it is
// private. private_area in dashboard/jobnames.py is the same rule, for jobs that have no note.
func PrivateName(home, project, cwd string, args []string) string {
	at := func(s string) string { return strings.ReplaceAll(s, home, "@HOME@") }
	where, text := at(cwd), at(strings.Join(args, " "))
	places := []string{project}
	for _, m := range inHomeRe.FindAllStringSubmatch(where+" "+text, -1) {
		places = append(places, m[1])
	}
	if where == "@HOME@" { // paths written from the home folder
		for _, w := range splitWordsRe.Split(text, -1) {
			if strings.Contains(w, "/") && !strings.ContainsAny(w[:1], "/~$@") {
				places = append(places, "/"+w)
			}
		}
	}
	for _, p := range places {
		if m := privateNameRe.FindStringSubmatch(p); m != nil {
			return strings.ToUpper(m[1][:1]) + strings.ToLower(m[1][1:])
		}
	}
	return ""
}

var secretRes = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`(?i)(bearer|basic)\s+[^\s'"]+`), "$1 ***"},
	{regexp.MustCompile(`(?i)([\w-]*(?:token|secret|passw(?:or)?d|api[_-]?key|credential|cookie|auth)[\w-]*(?:\s*[=:]\s*|\s+))("[^"]*"|'[^']*'|[^\s'"]+)`), "$1***"},
	{regexp.MustCompile(`(//)[^/\s:@]+:[^/\s@]+@`), "$1***@"},
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user|sshpass\s+-p)\s*)\S+`), "$1***"},
	{regexp.MustCompile(`\b(?:sk|pk|rk|ghp|gho|ghs|github_pat|xox[a-z]|glpat|hf|AKIA|AIza|ya29|eyJ)[-_.\w]{12,}`), "***"},
}

var (
	longKeyRe    = regexp.MustCompile(`[\w/.+=-]{28,}`)
	secretFlagRe = regexp.MustCompile(`(?i)^(?:-u|--user|--?[\w-]*(?:token|secret|passw(?:or)?d|key|credential|cookie|auth|header)[\w-]*)$`)
)

// WithoutSecrets takes out what looks like a password, token or key.
func WithoutSecrets(s string) string {
	for _, r := range secretRes {
		s = r.re.ReplaceAllString(s, r.to)
	}
	return longKeyRe.ReplaceAllStringFunc(s, func(w string) string {
		digits := strings.ContainsAny(w, "0123456789") && strings.Trim(w, "0123456789") != ""
		if strings.ContainsAny(w, "/.") || !digits || strings.ContainsAny(w, "_-") && (strings.ToLower(w) == w || strings.ToUpper(w) == w) {
			return w // a path or a file name
		}
		return "***"
	})
}

// NewJobNote is the note for a job, with secrets taken out and the command cut short.
func NewJobNote(home, project, kind, label, cwd string, args []string) JobNote {
	if p := PrivateName(home, project, cwd, args); p != "" {
		return JobNote{Private: p}
	}
	n := JobNote{Label: cutText(WithoutSecrets(label), 100), Kind: kind, Cwd: cwd, Chat: os.Getenv("COMPUTE_CHAT_ID")}
	left, hide := noteCmdMax, false
	for _, a := range args {
		if left <= 0 {
			break
		}
		if hide {
			a = "***"
		} else {
			a = cutText(WithoutSecrets(a), left)
		}
		hide = secretFlagRe.MatchString(a)
		n.Cmd = append(n.Cmd, a)
		left -= len(a) + 1
	}
	return n
}

func cutText(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}

// NotesPath is where notes go: next to the scheduler's own record.
func NotesPath() string {
	if p := os.Getenv("COMPUTED_NAMES"); p != "" {
		return p
	}
	_, db := DefaultPaths()
	return filepath.Join(filepath.Dir(db), "names.jsonl")
}

// Save adds the note as one line that only your account can read. A note is never worth stopping a job for.
func (n JobNote) Save(path string, id int64) error {
	n.ID, n.At = id, time.Now().Unix()
	line, err := json.Marshal(n)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > noteFileMax {
		if err := keepNewerHalf(path); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

func keepNewerHalf(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	b = b[len(b)/2:]
	b = b[bytes.IndexByte(b, '\n')+1:]
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}
