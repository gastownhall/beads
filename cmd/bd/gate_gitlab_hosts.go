package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// glabHost holds the per-host glab settings that decide which configured
// instance serves a project URL. Other keys, credentials included, are not read.
type glabHost struct {
	APIHost   string `yaml:"api_host"`
	Subfolder string `yaml:"subfolder"`
	SSHHost   string `yaml:"ssh_host"`
}

// glabHostsFunc is replaced in tests so that resolution never reads the
// developer's own glab configuration.
var glabHostsFunc = loadGLabHosts

// glabEnvOverrides are the environment variables glab lets override every
// host's setting of the same name.
var glabEnvOverrides = []struct {
	name string
	set  func(*glabHost, string)
}{
	{"GITLAB_API_HOST", func(h *glabHost, v string) { h.APIHost = v }},
	{"GITLAB_SUBFOLDER", func(h *glabHost, v string) { h.Subfolder = v }},
	{"GITLAB_SSH_HOST", func(h *glabHost, v string) { h.SSHHost = v }},
}

// glabConfigFiles lists the config.yml locations glab searches, in its order:
// GLAB_CONFIG_DIR alone when set, else the legacy ~/.config/glab-cli, then the
// platform config directories.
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
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		dirs = append(dirs, local)
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		dirs = append(dirs, dir)
	}
	files := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		files = append(files, filepath.Join(dir, "glab-cli", "config.yml"))
	}
	return files
}

// loadGLabHosts reads the hosts section of the first glab config file that
// exists. No config file is not an error: glab then knows only its defaults.
func loadGLabHosts() (map[string]glabHost, error) {
	for _, path := range glabConfigFiles() {
		data, err := os.ReadFile(path) // #nosec G304 -- glab's own config location
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read glab config %s: %w", path, err)
		}
		return parseGLabHosts(data, path)
	}
	return nil, nil
}

func parseGLabHosts(data []byte, path string) (map[string]glabHost, error) {
	var config struct {
		Hosts map[string]glabHost `yaml:"hosts"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("parse glab config %s: %w", path, err)
	}
	for key, host := range config.Hosts {
		for _, override := range glabEnvOverrides {
			if value := os.Getenv(override.name); value != "" {
				override.set(&host, value)
			}
		}
		config.Hosts[key] = host
	}
	return config.Hosts, nil
}

// glabAPIBase returns the host and subfolder glab sends API requests for key
// to: a subfolder setting wins over a path in api_host, and an api_host without
// a path only replaces the host.
func glabAPIBase(key string, host glabHost) (base, subfolder string) {
	base, subfolder = key, strings.Trim(host.Subfolder, "/")
	apiHost, apiPath, hasPath := strings.Cut(host.APIHost, "/")
	switch {
	case host.APIHost == "":
	case subfolder == "" && hasPath:
		base, subfolder = apiHost, strings.Trim(apiPath, "/")
	case !hasPath:
		base = apiHost
	}
	return base, subfolder
}

type glabHostMatch struct {
	key, path string
	depth     int
	exact     bool
}

// matchGLabHost finds the glab host entry that serves a project URL with host
// urlHost and path urlPath. An entry matches when urlHost is its config key or
// its ssh_host, with its subfolder stripped from the path when present, or is
// its API host with the path under its subfolder. The entry that strips the
// longest subfolder wins, then the one whose key is urlHost; any other tie is
// ambiguous.
func matchGLabHost(urlHost, urlPath string, hosts map[string]glabHost) (key, path string, matched bool, err error) {
	var best []glabHostMatch
	for k, host := range hosts {
		m, ok := matchOneGLabHost(urlHost, urlPath, k, host)
		if !ok {
			continue
		}
		if len(best) > 0 && m.depth < best[0].depth {
			continue
		}
		if len(best) > 0 && m.depth > best[0].depth {
			best = best[:0]
		}
		best = append(best, m)
	}
	if len(best) == 0 {
		return "", "", false, nil
	}
	if len(best) == 1 {
		return best[0].key, best[0].path, true, nil
	}
	var exact []glabHostMatch
	keys := make([]string, 0, len(best))
	for _, m := range best {
		keys = append(keys, m.key)
		if m.exact {
			exact = append(exact, m)
		}
	}
	if len(exact) == 1 {
		return exact[0].key, exact[0].path, true, nil
	}
	sort.Strings(keys)
	return "", "", false, fmt.Errorf("GitLab host %q matches several glab hosts (%s); use the URL of one of them", urlHost, strings.Join(keys, ", "))
}

func matchOneGLabHost(urlHost, urlPath, key string, host glabHost) (glabHostMatch, bool) {
	base, subfolder := glabAPIBase(key, host)
	stripped, underSubfolder := urlPath, false
	if subfolder != "" {
		stripped, underSubfolder = strings.CutPrefix(urlPath, subfolder+"/")
	}
	exact := strings.EqualFold(urlHost, key)
	named := exact || (host.SSHHost != "" && strings.EqualFold(urlHost, host.SSHHost))
	viaAPI := strings.EqualFold(urlHost, base) && (subfolder == "" || underSubfolder)
	if !named && !viaAPI {
		return glabHostMatch{}, false
	}
	m := glabHostMatch{key: key, path: urlPath, exact: exact}
	if underSubfolder {
		m.path, m.depth = stripped, len(strings.Split(subfolder, "/"))
	}
	return m, true
}
