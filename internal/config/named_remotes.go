package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/lockfile"
	"gopkg.in/yaml.v3"
)

// ErrRemoteConflict means another command has locked or changed the registry.
var ErrRemoteConflict = errors.New("remote settings changed, retry")

// NamedRemote is a personal endpoint. Never read these settings from the
// merged project config: a checkout must not redefine a user's destination.
type NamedRemote struct {
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
	// Distinguish a removed and re-created name even at the same URL.
	Scope              string `yaml:"scope,omitempty" json:"scope,omitempty"`
	Registration       string `yaml:"registration,omitempty" json:"-"`
	Account            string `yaml:"account,omitempty" json:"account,omitempty"`
	Verified           bool   `yaml:"verified,omitempty" json:"verified"`
	URL                string `yaml:"url" json:"url"`
	ProtocolPreference string `yaml:"protocol-preference,omitempty" json:"protocolPreference,omitempty"`
	Protocol           string `yaml:"protocol,omitempty" json:"protocol,omitempty"`
	Project            string `yaml:"project-id,omitempty" json:"project_id,omitempty"`
	Native             bool   `yaml:"native-bdp,omitempty" json:"native_bdp,omitempty"`
	// CAFile, an absolute path in clean form, becomes the remote's whole TLS
	// trust root. Only the user's own config sets it; no command writes it.
	// There is no plaintext grant: a named remote is HTTPS outside loopback.
	CAFile string `yaml:"ca-file,omitempty" json:"ca_file,omitempty"`
}

type PersonalRemotes struct {
	Directories map[string]string      `yaml:"remote-directories"`
	Remotes     map[string]NamedRemote `yaml:"remotes"`
	Default     string                 `yaml:"remote-default"`
	path        string
	original    []byte
	doc         yaml.Node
}

func LoadPersonalRemotes() (*PersonalRemotes, error) {
	path, err := UserConfigYamlPath()
	if err != nil {
		return nil, err
	}
	r := &PersonalRemotes{path: path}
	data, err := os.ReadFile(path) //nolint:gosec // user configuration path
	if err != nil && !IsAbsentPath(err) {
		return nil, err
	}
	r.original = data
	docs, err := yamlDocuments(string(data))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if len(docs) > 1 {
		return nil, fmt.Errorf("%s contains multiple YAML documents, refusing to edit remote settings", path)
	}
	if len(docs) == 1 {
		r.doc = *docs[0]
		if r.doc.Content[0].Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s must be a mapping", path)
		}
		if err = r.doc.Decode(r); err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
	}
	if r.Remotes == nil {
		r.Remotes = make(map[string]NamedRemote)
	}
	if r.Directories == nil {
		r.Directories = make(map[string]string)
	}
	return r, nil
}

// Save preserves unrelated keys and comments. Refuse to write a stale
// snapshot, particularly after waiting for a connection handshake.
func (r *PersonalRemotes) Save() error {
	return r.WithRegistryLock(func(save func() error) error { return save() })
}

// WithRegistryLock serializes remote mutations and login publication using
// the same personal lock. Revalidate the snapshot after acquiring the lock.
// Call save only inside the callback. Never prompt or probe a server here.
func (r *PersonalRemotes) WithRegistryLock(fn func(save func() error) error) error {
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "auth.json.lock"), os.O_CREATE|os.O_RDWR, 0600) // #nosec G304 -- fixed personal registry lock
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := lockfile.FlockExclusiveNonBlocking(lock); err != nil {
		return fmt.Errorf("cannot lock remote settings, retry after other remote commands finish: %w", ErrRemoteConflict)
	}
	defer func() { _ = lockfile.FlockUnlock(lock) }()
	if err := r.checkSnapshot(); err != nil {
		return err
	}
	return fn(r.saveLocked)
}

// LockRemoteAccount serializes one provider account while interactive work
// runs outside the registry lock. The caller supplies a digest, never a name.
func (r *PersonalRemotes) LockRemoteAccount(key [32]byte) (func(), error) {
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	lock, err := root.OpenFile(fmt.Sprintf("session-%x.lock", key), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := lockfile.FlockExclusiveNonBlocking(lock); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("account in use, retry when the other login finishes: %w", ErrRemoteConflict)
	}
	return func() { _ = lockfile.FlockUnlock(lock); _ = lock.Close() }, nil
}

func (r *PersonalRemotes) checkSnapshot() error {
	current, err := os.ReadFile(r.path) //nolint:gosec // user configuration path
	missing := IsAbsentPath(err)
	if err != nil && !missing {
		return err
	}
	if !bytes.Equal(current, r.original) {
		return fmt.Errorf("%s changed during remote selection: %w", r.path, ErrRemoteConflict)
	}
	return nil
}

func (r *PersonalRemotes) saveLocked() error {
	if err := r.checkSnapshot(); err != nil {
		return err
	}
	if len(r.doc.Content) == 0 {
		r.doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := r.doc.Content[0]
	for _, item := range []struct {
		k string
		v any
	}{{"remotes", r.Remotes}, {"remote-default", r.Default}, {"remote-directories", r.Directories}} {
		var value yaml.Node
		if err := value.Encode(item.v); err != nil {
			return err
		}
		i := findMappingChild(root, item.k)
		if i < 0 {
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: item.k}, &value)
		} else {
			root.Content[i+1] = &value
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&r.doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	if r.original == nil {
		if err := os.MkdirAll(filepath.Dir(r.path), 0700); err != nil {
			return err
		}
		return atomicfile.WriteFile(r.path, out.Bytes(), 0600)
	}
	return replaceConfigYaml(r.path, out.Bytes())
}

// IsAbsentPath reports whether err says nothing is at a path: it does not
// exist, or a directory on the way to it is a file, as under a HOME that is
// not a directory. bd reports an unusable HOME itself, with its own advice;
// a personal file under one holds nothing, as a missing file holds nothing,
// so a command that needs none of it still runs.
func IsAbsentPath(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
