package embeddeddolt

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestHasRepository(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, beadsDir string)
		want  bool
	}{
		{name: "missing root", want: false},
		{
			name: "empty root",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				if err := os.Mkdir(filepath.Join(beadsDir, "embeddeddolt"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
		{
			name: "empty repository marker",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(beadsDir, "embeddeddolt", "beads", ".dolt"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
		{
			name: "nonempty repository marker",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				marker := filepath.Join(beadsDir, "embeddeddolt", "beads", ".dolt")
				if err := os.MkdirAll(marker, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(marker, "opaque-entry"), []byte("not inspected"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
		{
			name: "symlink marker is refused",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				databaseDir := filepath.Join(beadsDir, "embeddeddolt", "beads")
				if err := os.MkdirAll(databaseDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(beadsDir, filepath.Join(databaseDir, ".dolt")); err != nil {
					t.Fatal(err)
				}
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			beadsDir := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, beadsDir)
			}
			if got := HasRepository(beadsDir); got != tt.want {
				t.Fatalf("HasRepository() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDatabases(t *testing.T) {
	// seed creates database under root with a nonempty .dolt marker.
	seed := func(t *testing.T, root, database string) {
		t.Helper()
		marker := filepath.Join(root, database, ".dolt")
		if err := os.MkdirAll(marker, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(marker, "opaque-entry"), []byte("not inspected"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, beadsDir string)
		want  []string
	}{
		{name: "missing root"},
		{
			name: "one database",
			setup: func(t *testing.T, beadsDir string) {
				seed(t, filepath.Join(beadsDir, "embeddeddolt"), "proj")
			},
			want: []string{"proj"},
		},
		{
			name: "several databases are sorted",
			setup: func(t *testing.T, beadsDir string) {
				root := filepath.Join(beadsDir, "embeddeddolt")
				seed(t, root, "proj")
				seed(t, root, "beads")
			},
			want: []string{"beads", "proj"},
		},
		{
			name: "entries failing the marker probe are skipped",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				root := filepath.Join(beadsDir, "embeddeddolt")
				seed(t, root, "proj")
				if err := os.MkdirAll(filepath.Join(root, "empty", ".dolt"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "notes"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(root, "proj"), filepath.Join(root, "linked")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"proj"},
		},
		{
			name: "symlink root is refused",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				elsewhere := t.TempDir()
				seed(t, elsewhere, "proj")
				if err := os.Symlink(elsewhere, filepath.Join(beadsDir, "embeddeddolt")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			beadsDir := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, beadsDir)
			}
			if got := Databases(beadsDir); !slices.Equal(got, tt.want) {
				t.Fatalf("Databases() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProbeRepository(t *testing.T) {
	// seed creates database under root with a nonempty .dolt marker.
	seed := func(t *testing.T, root, database string) {
		t.Helper()
		marker := filepath.Join(root, database, ".dolt")
		if err := os.MkdirAll(marker, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(marker, "opaque-entry"), []byte("not inspected"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// unreadable takes every permission off dir for the rest of the test.
	unreadable := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, beadsDir string)
		want  bool
		// wantErr, when set, is the error the probe returns, matched with
		// errors.Is; anyErr asks for an error of any kind.
		wantErr error
		anyErr  bool
		// permissions marks a case that needs permission bits to stop a
		// read, which they do not for root or on Windows.
		permissions bool
	}{
		{name: "missing root"},
		{
			name: "root with no database",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				root := filepath.Join(beadsDir, "embeddeddolt")
				if err := os.MkdirAll(filepath.Join(root, "empty", ".dolt"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(root, "unmarked"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".lock"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "one database",
			setup: func(t *testing.T, beadsDir string) {
				seed(t, filepath.Join(beadsDir, "embeddeddolt"), "proj")
			},
			want: true,
		},
		{
			name: "root behind a symbolic link",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				elsewhere := t.TempDir()
				seed(t, elsewhere, "proj")
				if err := os.Symlink(elsewhere, filepath.Join(beadsDir, "embeddeddolt")); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
		{
			name: "marker behind a symbolic link",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				elsewhere := t.TempDir()
				seed(t, elsewhere, "proj")
				databaseDir := filepath.Join(beadsDir, "embeddeddolt", "proj")
				if err := os.MkdirAll(databaseDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(elsewhere, "proj", ".dolt"), filepath.Join(databaseDir, ".dolt")); err != nil {
					t.Fatal(err)
				}
			},
			want: true,
		},
		{
			// The engine's data-directory scan lists entries without
			// following links, so it does not serve this database.
			name: "database directory behind a symbolic link is skipped",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				elsewhere := t.TempDir()
				seed(t, elsewhere, "proj")
				root := filepath.Join(beadsDir, "embeddeddolt")
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(elsewhere, "proj"), filepath.Join(root, "proj")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// An unmounted disk the root was linked to.
			name: "root a dangling symbolic link",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(beadsDir, "embeddeddolt")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: fs.ErrNotExist,
		},
		{
			// An unmounted disk a database's .dolt marker was linked to.
			name: "marker a dangling symbolic link",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				databaseDir := filepath.Join(beadsDir, "embeddeddolt", "proj")
				if err := os.MkdirAll(databaseDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(t.TempDir(), "gone"), filepath.Join(databaseDir, ".dolt")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: fs.ErrNotExist,
		},
		{
			name: "root not a directory",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(beadsDir, "embeddeddolt"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			anyErr: true,
		},
		{
			name: "unreadable root",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				root := filepath.Join(beadsDir, "embeddeddolt")
				seed(t, root, "proj")
				unreadable(t, root)
			},
			wantErr:     fs.ErrPermission,
			permissions: true,
		},
		{
			name: "unreadable database directory",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				root := filepath.Join(beadsDir, "embeddeddolt")
				seed(t, root, "proj")
				unreadable(t, filepath.Join(root, "proj"))
			},
			wantErr:     fs.ErrPermission,
			permissions: true,
		},
		{
			name: "unreadable marker",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				root := filepath.Join(beadsDir, "embeddeddolt")
				seed(t, root, "proj")
				unreadable(t, filepath.Join(root, "proj", ".dolt"))
			},
			wantErr:     fs.ErrPermission,
			permissions: true,
		},
		{
			// A database found is the answer, whatever else is there.
			name: "database beside an unreadable directory",
			setup: func(t *testing.T, beadsDir string) {
				t.Helper()
				root := filepath.Join(beadsDir, "embeddeddolt")
				seed(t, root, "proj")
				if err := os.Mkdir(filepath.Join(root, "lost+found"), 0o700); err != nil {
					t.Fatal(err)
				}
				unreadable(t, filepath.Join(root, "lost+found"))
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.permissions && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("permission bits do not stop this user's reads here")
			}
			beadsDir := t.TempDir()
			if tt.setup != nil {
				tt.setup(t, beadsDir)
			}
			got, err := ProbeRepository(beadsDir)
			switch {
			case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
				t.Fatalf("ProbeRepository() error = %v, want %v", err, tt.wantErr)
			case tt.anyErr && err == nil:
				t.Fatal("ProbeRepository() error = nil, want one")
			case tt.wantErr == nil && !tt.anyErr && err != nil:
				t.Fatalf("ProbeRepository() error = %v, want none", err)
			}
			if got != tt.want {
				t.Fatalf("ProbeRepository() = %v, want %v", got, tt.want)
			}
		})
	}
}
