package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// glabHost holds the per-host glab settings that decide which configured
// instance serves a project URL. Other keys, credentials included, are not read.
type glabHost struct {
	APIHost   string
	Subfolder string
	SSHHost   string
	// Own is set when the host's entry sets any of the settings above itself
	// and no environment variable overrides them for every host.
	Own bool
	// Default marks glab's default host, which inherited settings target.
	Default bool
}

// glabHostsFunc is replaced in tests so that resolution never reads the
// developer's own glab configuration.
var glabHostsFunc = loadGLabHosts

const glabDefaultHost = "gitlab.com"

// glabHostSettings maps each setting to its config key and the environment
// variable that overrides it for every host. glab matches config keys
// literally in the file; its gitlab_* aliases apply only on the command line.
var glabHostSettings = []struct {
	key string
	env string
	set func(*glabHost, string)
}{
	{"api_host", "GITLAB_API_HOST", func(h *glabHost, v string) { h.APIHost = v }},
	{"subfolder", "GITLAB_SUBFOLDER", func(h *glabHost, v string) { h.Subfolder = v }},
	{"ssh_host", "GITLAB_SSH_HOST", func(h *glabHost, v string) { h.SSHHost = v }},
}

// glabConfigFiles lists the config.yml locations glab searches, in its Linux
// order: GLAB_CONFIG_DIR alone when set, else the legacy ~/.config/glab-cli,
// the user config directories, then the system-wide XDG directories. Other
// platforms' system directories are not searched; user-level files come first.
func glabConfigFiles() []string {
	if dir := os.Getenv("GLAB_CONFIG_DIR"); dir != "" {
		return []string{filepath.Join(dir, "config.yml")}
	}
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".config"))
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		dirs = append(dirs, xdg)
	}
	if runtime.GOOS == "windows" && os.Getenv("LOCALAPPDATA") != "" {
		dirs = append(dirs, os.Getenv("LOCALAPPDATA"))
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		dirs = append(dirs, dir)
	}
	systemDirs := filepath.SplitList(os.Getenv("XDG_CONFIG_DIRS"))
	if len(systemDirs) == 0 && runtime.GOOS != "windows" {
		systemDirs = []string{"/etc/xdg"}
	}
	dirs = append(dirs, systemDirs...)
	files := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		files = append(files, filepath.Join(dir, "glab-cli", "config.yml"))
	}
	return files
}

// loadGLabHosts reads the hosts of the first glab config file that exists,
// with root-level settings and environment overrides applied as glab applies
// them. The default host (GITLAB_HOST, GITLAB_URI, GL_HOST, the root host key,
// or gitlab.com) is always present, since glab serves it without an entry.
// glab's CI auto-login variables (GLAB_ENABLE_CI_AUTOLOGIN) are not modeled.
func loadGLabHosts() (map[string]glabHost, error) {
	var root *yaml.Node
	for _, path := range glabConfigFiles() {
		data, err := os.ReadFile(path) // #nosec G304 -- glab's own config location
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read glab config %s: %w", path, err)
		}
		var doc yaml.Node
		// yaml errors quote the input, which may hold a token.
		if yaml.Unmarshal(data, &doc) != nil {
			return nil, fmt.Errorf("parse glab config %s: invalid YAML", path)
		}
		root = yamlMappingRoot(&doc)
		break
	}
	return glabHostsFromConfig(root), nil
}

func glabHostsFromConfig(root *yaml.Node) map[string]glabHost {
	var defaults glabHost
	readGLabHostSettings(root, &defaults)
	hosts := map[string]glabHost{}
	if entries := yamlMappingValue(root, "hosts"); entries != nil {
		for i := 0; i+1 < len(entries.Content); i += 2 {
			key := entries.Content[i].Value
			if _, seen := hosts[key]; seen || key == "" {
				continue
			}
			host := defaults
			host.Own = readGLabHostSettings(resolveYAMLAlias(entries.Content[i+1]), &host)
			hosts[key] = host
		}
	}
	defaultHost := firstNonEmpty(os.Getenv("GITLAB_HOST"), os.Getenv("GITLAB_URI"), os.Getenv("GL_HOST"), yamlScalar(root, "host"), glabDefaultHost)
	if _, rest, ok := strings.Cut(defaultHost, "://"); ok {
		defaultHost = rest
	}
	// glab api --hostname never applies a path in GITLAB_HOST, so drop it.
	defaultHost, _, _ = strings.Cut(defaultHost, "/")
	defaultHost = glabHostKey(hosts, defaultHost)
	if defaultHost != "" {
		host, ok := hosts[defaultHost]
		if !ok {
			host = defaults
		}
		host.Default = true
		hosts[defaultHost] = host
	}
	for key, host := range hosts {
		for _, setting := range glabHostSettings {
			if value := os.Getenv(setting.env); value != "" {
				setting.set(&host, value)
				host.Own = false
			}
		}
		hosts[key] = host
	}
	return hosts
}

// glabHostKey returns the configured key that names host, ignoring case, or
// host in lower case when no key does.
func glabHostKey(hosts map[string]glabHost, host string) string {
	if _, ok := hosts[host]; ok {
		return host
	}
	for key := range hosts {
		if strings.EqualFold(key, host) {
			return key
		}
	}
	return strings.ToLower(host)
}

// readGLabHostSettings overwrites host's settings with the scalar values node
// sets and reports whether it set any.
func readGLabHostSettings(node *yaml.Node, host *glabHost) bool {
	set := false
	for _, setting := range glabHostSettings {
		if value := yamlScalar(node, setting.key); value != "" {
			setting.set(host, value)
			set = true
		}
	}
	return set
}

func resolveYAMLAlias(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func yamlMappingRoot(doc *yaml.Node) *yaml.Node {
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		return resolveYAMLAlias(doc.Content[0])
	}
	return nil
}

// yamlMappingValue returns the mapping stored under key in node, or nil.
func yamlMappingValue(node *yaml.Node, key string) *yaml.Node {
	value := yamlValue(node, key)
	if value == nil || value.Kind != yaml.MappingNode {
		return nil
	}
	return value
}

// yamlScalar returns the scalar stored under key in node, or "".
func yamlScalar(node *yaml.Node, key string) string {
	value := yamlValue(node, key)
	if value == nil || value.Kind != yaml.ScalarNode {
		return ""
	}
	return value.Value
}

// yamlValue returns the first value stored under key in a mapping node.
func yamlValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return resolveYAMLAlias(node.Content[i+1])
		}
	}
	return nil
}

// glabAPIBase returns the host and subfolder glab sends API requests for key
// to: a subfolder setting wins over a path in api_host, an api_host without a
// path only replaces the host, and an API host of gitlab.com has no subfolder.
func glabAPIBase(key string, host glabHost) (base, subfolder string) {
	base, subfolder = key, strings.Trim(host.Subfolder, "/")
	if apiHost, apiPath, hasPath := strings.Cut(host.APIHost, "/"); !hasPath && apiHost != "" {
		base = apiHost
	} else if hasPath && subfolder == "" {
		base, subfolder = apiHost, strings.Trim(apiPath, "/")
	}
	if strings.EqualFold(base, glabDefaultHost) {
		subfolder = ""
	}
	return base, subfolder
}

type glabHostMatch struct {
	key, path string
	// rank orders candidates: subfolder depth stripped, then an exact key, an
	// entry's own settings, and glab's default host.
	rank [4]int
}

// matchGLabHost finds the glab host entry that serves a project URL with host
// urlHost and path urlPath. An entry matches when urlHost is its config key or
// its ssh_host, with its subfolder stripped from the path when present, or is
// its API host with the path under its subfolder. Ties go to the entry that
// strips the longest subfolder, then the one whose key is urlHost, then one
// whose own entry sets its settings, then glab's default host; a tie past those
// is ambiguous.
func matchGLabHost(urlHost, urlPath string, hosts map[string]glabHost) (key, path string, matched bool, err error) {
	var best []glabHostMatch
	for k, host := range hosts {
		m, ok := matchOneGLabHost(urlHost, urlPath, k, host)
		if !ok {
			continue
		}
		switch {
		case len(best) == 0 || m.rank == best[0].rank:
			best = append(best, m)
		case compareRank(m.rank, best[0].rank) > 0:
			best = append(best[:0], m)
		}
	}
	if len(best) == 0 {
		return "", "", false, nil
	}
	if len(best) == 1 {
		return best[0].key, best[0].path, true, nil
	}
	keys := make([]string, 0, len(best))
	for _, m := range best {
		keys = append(keys, m.key)
	}
	sort.Strings(keys)
	example := keys[0]
	if strings.EqualFold(example, glabDefaultHost) {
		example = keys[1]
	}
	return "", "", false, fmt.Errorf("GitLab host %q matches several glab hosts (%s); use a URL whose host is one of those config keys, such as https://%s/NAMESPACE/PROJECT", urlHost, strings.Join(keys, ", "), example)
}

func compareRank(a, b [4]int) int {
	return slices.Compare(a[:], b[:])
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

func matchOneGLabHost(urlHost, urlPath, key string, host glabHost) (glabHostMatch, bool) {
	base, subfolder := glabAPIBase(key, host)
	stripped, underSubfolder := urlPath, false
	if subfolder != "" {
		stripped, underSubfolder = strings.CutPrefix(urlPath, subfolder+"/")
	}
	exact := strings.EqualFold(urlHost, key)
	// glab never routes an ssh_host to gitlab.com, so an inherited one does not
	// make gitlab.com a candidate.
	sshHost := host.SSHHost != "" && !strings.EqualFold(base, glabDefaultHost) && strings.EqualFold(urlHost, host.SSHHost)
	named := exact || sshHost
	viaAPI := strings.EqualFold(urlHost, base) && (subfolder == "" || underSubfolder)
	if !named && !viaAPI {
		return glabHostMatch{}, false
	}
	m := glabHostMatch{key: key, path: urlPath, rank: [4]int{0, boolRank(exact), boolRank(host.Own), boolRank(host.Default)}}
	if underSubfolder {
		m.path, m.rank[0] = stripped, len(strings.Split(subfolder, "/"))
	}
	return m, true
}
