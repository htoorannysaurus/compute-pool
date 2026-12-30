package compute

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testHome = "/srv/dev"

func TestPrivateName(t *testing.T) {
	for _, c := range []struct{ project, cwd, cmd, want string }{
		{"photos", testHome + "/private/photos", "python3 thumbs.py", "Private"},
		{"misc", testHome, "python3 notes/health/a.py", "Health"},
		{"misc", testHome + "/scratch", "bash -c 'python3 ~/notes/finance/a.py'", "Finance"},
		{"misc", testHome + "/scratch", "python3 " + testHome + "/personal/a.py", "Personal"},
		{"my-finance-app", testHome + "/projects/x", "python3 a.py", "Finance"},
		{"my-app", testHome + "/projects/my-app", "curl localhost/health", ""},
		{"my-app", testHome + "/projects/my-app", "go test ./...", ""},
	} {
		if got := PrivateName(testHome, c.project, c.cwd, strings.Fields(c.cmd)); got != c.want {
			t.Errorf("%s in %s: got %q, want %q", c.cmd, c.cwd, got, c.want)
		}
	}
}

func TestPrivateNoteKeepsNothing(t *testing.T) {
	t.Setenv("COMPUTE_CHAT_ID", "thread-1")
	n := NewJobNote(testHome, "finance", "tax", "Sorting receipts", testHome+"/x", []string{"python3", "tax.py"})
	b, _ := json.Marshal(n)
	if string(b) != `{"id":0,"at":0,"private":"Finance"}` {
		t.Errorf("a private job keeps more than its neutral name: %s", b)
	}
}

func TestNoteHidesSecretsAndIsCutShort(t *testing.T) {
	t.Setenv("COMPUTE_CHAT_ID", "thread-1")
	n := NewJobNote(testHome, "x", "", "Pull with token=hunter2", testHome+"/x", []string{
		"curl", "-H", "Authorization: Bearer hunter2", "--api-key", "hunter2", "TOKEN=hunter2", "-u", "me:hunter2", "https://me:hunter2@example.com",
		"bash", "-c", "PASSWORD='hunter2' go; curl -u me:hunter2 y", "sk-ant-hunter2hunter2", "Ab3dEf6hIj9lMn2pQr5tUv8xYz1234", strings.Repeat("a", 5000),
	})
	b, _ := json.Marshal(n)
	for _, bad := range []string{"hunter2", "Ab3dEf6"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("%q was kept: %s", bad, b)
		}
	}
	if len(b) > 2200 || n.Chat != "thread-1" {
		t.Errorf("note is %d long, chat %q", len(b), n.Chat)
	}
	long := testHome + "/scratch/compare/verify_all_features_123456789.mjs"
	if WithoutSecrets(long) != long {
		t.Errorf("a path was taken for a key: %s", WithoutSecrets(long))
	}
}

func TestSaveNote(t *testing.T) {
	p := filepath.Join(t.TempDir(), "names.jsonl")
	if err := os.WriteFile(p, []byte(strings.Repeat(strings.Repeat("x", 99)+"\n", noteFileMax/100+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (JobNote{Label: "Hello"}).Save(p, 7); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var got JobNote
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &got); err != nil || got.ID != 7 || got.Label != "Hello" || got.At == 0 {
		t.Errorf("last line %q: %v", lines[len(lines)-1], err)
	}
	if len(b) > noteFileMax*2/3 || len(lines[0]) != 99 || st.Mode().Perm() != 0o600 {
		t.Errorf("not cut to its newer half: %d long, first line %d, mode %v", len(b), len(lines[0]), st.Mode())
	}
}
