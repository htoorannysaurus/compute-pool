// Package poolconf reads the one settings file every part of the pool shares: KEY=VALUE lines in
// ~/.config/compute-pool/config.env (or the file named by COMPUTE_POOL_CONFIG). The environment wins over the file.
package poolconf

import (
	"os"
	"path/filepath"
	"strings"
)

func init() { load(Path()) }

// Dir is where the settings live.
func Dir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "compute-pool")
}

// Path is the settings file.
func Path() string {
	if p := os.Getenv("COMPUTE_POOL_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(Dir(), "config.env")
}

func load(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for line := range strings.Lines(string(raw)) {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if k = strings.TrimSpace(k); !ok || k == "" || strings.HasPrefix(k, "#") {
			continue
		}
		if _, set := os.LookupEnv(k); !set {
			_ = os.Setenv(k, strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
}

// Get returns a setting, with ~/ and $HOME/ at its start filled in.
func Get(key, fallback string) string {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	home, _ := os.UserHomeDir()
	for _, pre := range []string{"~/", "$HOME/"} {
		if rest, ok := strings.CutPrefix(v, pre); ok {
			return filepath.Join(home, rest)
		}
	}
	return v
}

// List splits a comma-separated setting.
func List(key string) []string {
	var out []string
	for _, w := range strings.Split(os.Getenv(key), ",") {
		if w = strings.TrimSpace(w); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// Group is a project name and the folder-name prefixes that belong to it.
type Group struct {
	Name     string
	Prefixes []string
}

// Groups reads "name=prefix,prefix;name=prefix".
func Groups(key string) []Group {
	var out []Group
	for _, part := range strings.Split(os.Getenv(key), ";") {
		name, pres, _ := strings.Cut(part, "=")
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		g := Group{Name: name}
		for _, p := range strings.Split(pres, ",") {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
				g.Prefixes = append(g.Prefixes, p)
			}
		}
		out = append(out, g)
	}
	return out
}

// MacHost is the MacBook's name in ~/.ssh/config.
func MacHost() string { return Get("COMPUTE_MAC_HOST", "laptop") }

// PCHosts are the PC's names in ~/.ssh/config: one for each system it starts in.
func PCHosts() []string {
	var out []string
	for _, k := range []string{"COMPUTE_PC_LINUX_HOST", "COMPUTE_PC_WINDOWS_HOST"} {
		if v := os.Getenv(k); v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return []string{"workstation"}
	}
	return out
}

// ColabDir holds colab-run and its ssh_config.
func ColabDir() string {
	home, _ := os.UserHomeDir()
	return Get("COLAB_REMOTE_DIR", filepath.Join(home, "compute-pool", "colab"))
}
