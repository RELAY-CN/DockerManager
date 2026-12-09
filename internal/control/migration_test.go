package control

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func exportingMigration(t *testing.T) (*Service, Migration) {
	t.Helper()
	s, _ := fixture(t)
	source, _ := nodeFixture(t, s, 2)
	target, _ := nodeFixture(t, s, 2)
	w, err := s.CreateWorkload("migration", specFixture(source))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(source.ID, w.ID, Report{Revision: w.Revision, State: "running"}); err != nil {
		t.Fatal(err)
	}
	m, err := s.StartMigration(MigrationRequest{WorkloadID: w.ID, SourceNodeID: source.ID, TargetNodeID: target.ID, Revision: w.Revision, RequestID: "move"})
	if err != nil {
		t.Fatal(err)
	}
	w, _ = s.Workload(w.ID)
	if _, err = s.Report(source.ID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrationAssignments(source.ID); err != nil {
		t.Fatal(err)
	}
	m, _ = s.Migration(m.ID)
	return s, m
}

func TestMigrationResumesPartiallyWrittenChunk(t *testing.T) {
	s, m := exportingMigration(t)
	data := bytes.Repeat([]byte("archive"), 300)
	name := s.migrationArchive(m.ID)
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data[:123], 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMigrationChunk(m.ID, m.SourceNodeID, MigrationChunk{Data: data}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMigrationChunk(m.ID, m.SourceNodeID, MigrationChunk{Data: data}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMigrationChunk(m.ID, m.SourceNodeID, MigrationChunk{Data: []byte("wrong")}); statusOf(err) != 409 {
		t.Fatal(err)
	}
	if _, err := s.CompleteMigrationStep(m.ID, m.SourceNodeID, int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationCutoverFailureRetriesOnlyTarget(t *testing.T) {
	s, m := exportingMigration(t)
	data := bytes.Repeat([]byte("archive"), 300)
	checksum := fmt.Sprintf("%x", sha256.Sum256(data))
	if err := s.PutMigrationChunk(m.ID, m.SourceNodeID, MigrationChunk{Data: data}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteMigrationStep(m.ID, m.SourceNodeID, int64(len(data)), checksum); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteMigrationStep(m.ID, m.TargetNodeID, int64(len(data)), checksum); err != nil {
		t.Fatal(err)
	}
	w, _ := s.Workload(m.WorkloadID)
	if _, err := s.Report(m.TargetNodeID, w.ID, Report{Revision: w.Revision, State: "error", Error: "port occupied"}); err != nil {
		t.Fatal(err)
	}
	m, _ = s.Migration(m.ID)
	if m.State != MigrationFailedRequiresReconciliation {
		t.Fatalf("expected recoverable failure, got %s", m.State)
	}
	nodes, err := s.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.ID == m.TargetNodeID && n.UsedSlots != 1 {
			t.Fatalf("target reserved twice: %+v", n)
		}
	}
	m, err = s.RetryMigration(m.ID)
	if err != nil || m.State != MigrationCutover {
		t.Fatal(m.State, err)
	}
	assignments, err := s.MigrationAssignments(m.TargetNodeID)
	if err != nil || len(assignments) != 0 {
		t.Fatal("cutover must not import again", assignments, err)
	}
	w, _ = s.Workload(w.ID)
	if w.NodeID != m.TargetNodeID {
		t.Fatal("retry moved ownership back to source")
	}
	if _, err = s.Report(m.TargetNodeID, w.ID, Report{Revision: w.Revision, State: "running"}); err != nil {
		t.Fatal(err)
	}
	m, _ = s.Migration(m.ID)
	if m.State != MigrationCompleted {
		t.Fatal(m.State)
	}
}

func TestMigrationCleanupDoesNotBlockAssignments(t *testing.T) {
	s, m := exportingMigration(t)
	old := m
	old.ID, old.State = randomID(), MigrationCompleted
	if err := s.store.db.Update(func(tx *bolt.Tx) error { return put(tx, migrationsBucket, old.ID, old) }); err != nil {
		t.Fatal(err)
	}
	name := s.migrationArchive(old.ID)
	if err := os.MkdirAll(name, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(name, "unrelated"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	items, err := s.MigrationAssignments(m.SourceNodeID)
	if err != nil || len(items) != 1 || items[0].ID != m.ID {
		t.Fatal(items, err)
	}
}

func TestMigrationRejectsUpgradePersistently(t *testing.T) {
	s, m := exportingMigration(t)
	resources := Resources{CPUMillis: 1500, MemoryMiB: 768}
	if _, err := s.SetResources("upgrade", m.WorkloadID, resources); statusOf(err) != 422 {
		t.Fatalf("expected definitive rejection, got %v", err)
	}
	if err := s.store.db.Update(func(tx *bolt.Tx) error { m.State = MigrationCompleted; return put(tx, migrationsBucket, m.ID, m) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetResources("upgrade", m.WorkloadID, resources); statusOf(err) != 422 {
		t.Fatal("refunded request must remain rejected", err)
	}
}

func TestMigrationRejectsOldOrOfflineAgentsBeforeStopping(t *testing.T) {
	for _, source := range []bool{true, false} {
		s, _ := fixture(t)
		n, _ := nodeFixture(t, s, 2)
		target, _ := nodeFixture(t, s, 2)
		w, err := s.CreateWorkload("old-agent", specFixture(n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"}); err != nil {
			t.Fatal(err)
		}
		oldID := target.ID
		if source {
			oldID = n.ID
		}
		if _, err = s.Heartbeat(oldID, true, true, false, false); err != nil {
			t.Fatal(err)
		}
		_, err = s.StartMigration(MigrationRequest{WorkloadID: w.ID, SourceNodeID: n.ID, TargetNodeID: target.ID, Revision: w.Revision, RequestID: "old"})
		if statusOf(err) != 409 {
			t.Fatal("accepted old agent", err)
		}
		current, _ := s.Workload(w.ID)
		if current.Revision != w.Revision || current.DesiredState != "running" {
			t.Fatal("stopped old agent")
		}
	}
}
