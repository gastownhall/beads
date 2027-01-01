//go:build cgo

package main

import (
	"strings"
	"sync"
	"testing"
)

func TestProxiedServerLink(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)

	t.Run("link_default_blocks", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "lk")
		a := bdProxiedCreate(t, bd, p.dir, "Link from")
		b := bdProxiedCreate(t, bd, p.dir, "Link to")

		out, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "link", a.ID, b.ID)
		if err != nil {
			t.Fatalf("link failed: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(out, "Linked") {
			t.Errorf("expected 'Linked' output, got:\n%s", out)
		}

		db := openProxiedDB(t, p)
		assertProxiedDepExists(t, db, a.ID, b.ID)
	})

	t.Run("link_with_type", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "lt")
		a := bdProxiedCreate(t, bd, p.dir, "Rel from")
		b := bdProxiedCreate(t, bd, p.dir, "Rel to")

		if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "link", a.ID, b.ID, "--type", "related"); err != nil {
			t.Fatalf("link --type related failed: %v\nstderr:\n%s", err, stderr)
		}

		db := openProxiedDB(t, p)
		assertProxiedDepExistsWithType(t, db, a.ID, b.ID, "related")
	})

	t.Run("link_invalid_type_rejected", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "li")
		a := bdProxiedCreate(t, bd, p.dir, "Bad from")
		b := bdProxiedCreate(t, bd, p.dir, "Bad to")
		_, out, err := bdProxiedRunBuffers(t, bd, p.dir, "link", a.ID, b.ID, "--type", "")
		if err == nil {
			t.Errorf("expected invalid type to fail, got:\n%s", out)
		}
	})

	// Two opposite `bd link` processes start together. Each passes the cycle
	// check on its own snapshot unless the command takes the dependency graph
	// lock, so both used to succeed and leave a loop. The command is the subject
	// here: the editor has its own test in internal/storage/uow.
	t.Run("overlapping_links_keep_the_graph_acyclic", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "lo")

		// Several pairs, because without the lock two processes overlap often, not
		// always.
		for i := 0; i < 5; i++ {
			a := bdProxiedCreate(t, bd, p.dir, "Overlap A")
			b := bdProxiedCreate(t, bd, p.dir, "Overlap B")
			ends := [2][2]string{{a.ID, b.ID}, {b.ID, a.ID}}

			var errs [2]error
			var stderrs [2]string
			start := make(chan struct{})
			var wg sync.WaitGroup
			for n := range ends {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, stderrs[n], errs[n] = bdProxiedRunBuffers(t, bd, p.dir, "link", ends[n][0], ends[n][1])
				}()
			}
			close(start)
			wg.Wait()

			won := 0
			if errs[0] != nil {
				won = 1
			}
			lost := 1 - won
			if errs[won] != nil {
				t.Fatalf("pair %d: both links failed:\n%s\n%s", i, stderrs[0], stderrs[1])
			}
			if errs[lost] == nil {
				t.Fatalf("pair %d: both links were accepted, so %s and %s now block each other", i, a.ID, b.ID)
			}
			if !strings.Contains(stderrs[lost], "cycle") {
				t.Errorf("pair %d: the refused link should name the cycle, got:\n%s", i, stderrs[lost])
			}
			assertProxiedDepExists(t, openProxiedDB(t, p), ends[won][0], ends[won][1])
		}
	})
}

func TestProxiedServerChildren(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)

	p := newSharedProxiedProject(t, bd, "ch")
	parent := bdProxiedCreate(t, bd, p.dir, "Parent", "--type", "epic")
	c1 := bdProxiedCreate(t, bd, p.dir, "Child 1", "--parent", parent.ID)
	c2 := bdProxiedCreate(t, bd, p.dir, "Child 2", "--parent", parent.ID)

	out, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "children", parent.ID)
	if err != nil {
		t.Fatalf("children failed: %v\nstderr:\n%s", err, stderr)
	}
	if !strings.Contains(out, c1.ID) || !strings.Contains(out, c2.ID) {
		t.Errorf("expected both children in output, got:\n%s", out)
	}
}

func TestProxiedServerGateList(t *testing.T) {
	requireSharedProxiedServer(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)

	t.Run("db_wide_lists_gates", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "ga")
		gate := bdProxiedCreate(t, bd, p.dir, "A gate", "--type", "gate")
		bdProxiedCreate(t, bd, p.dir, "Not a gate", "--type", "task")

		out, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "gate", "list")
		if err != nil {
			t.Fatalf("gate list failed: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(out, gate.ID) {
			t.Errorf("expected gate %s in output, got:\n%s", gate.ID, out)
		}
	})

	t.Run("bead_scoped_lists_blocking_gates", func(t *testing.T) {
		t.Parallel()
		p := newSharedProxiedProject(t, bd, "gb")
		work := bdProxiedCreate(t, bd, p.dir, "Blocked work")
		gate := bdProxiedCreate(t, bd, p.dir, "Blocking gate", "--type", "gate")
		unrelated := bdProxiedCreate(t, bd, p.dir, "Unrelated gate", "--type", "gate")

		if _, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "link", work.ID, gate.ID); err != nil {
			t.Fatalf("link work->gate failed: %v\nstderr:\n%s", err, stderr)
		}

		out, stderr, err := bdProxiedRunBuffers(t, bd, p.dir, "gate", "list", work.ID)
		if err != nil {
			t.Fatalf("gate list <id> failed: %v\nstderr:\n%s", err, stderr)
		}
		if !strings.Contains(out, gate.ID) {
			t.Errorf("expected blocking gate %s in bead-scoped output, got:\n%s", gate.ID, out)
		}
		if strings.Contains(out, unrelated.ID) {
			t.Errorf("bead-scoped list must not include unrelated gate %s:\n%s", unrelated.ID, out)
		}
	})
}
