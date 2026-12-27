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

func stoppingMigration(t *testing.T) (*Service, Migration) {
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
	return s, m
}

func exportingMigration(t *testing.T) (*Service, Migration) {
	t.Helper()
	s, m := stoppingMigration(t)
	w, _ := s.Workload(m.WorkloadID)
	if _, err := s.Report(m.SourceNodeID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MigrationAssignments(m.SourceNodeID); err != nil {
		t.Fatal(err)
	}
	m, _ = s.Migration(m.ID)
	return s, m
}

func TestMigrationStopFailureRequiresConfirmedStopBeforeExport(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("recoveredBeforeRetry=%t", recovered), func(t *testing.T) {
			s, m := stoppingMigration(t)
			w, _ := s.Workload(m.WorkloadID)
			if _, err := s.Report(m.SourceNodeID, w.ID, Report{Revision: w.Revision, State: "error", Error: "stop failed"}); err != nil {
				t.Fatal(err)
			}
			failed, err := s.Migration(m.ID)
			if err != nil || failed.State != MigrationFailedRequiresReconciliation || failed.Error != "stop failed" || failed.Version != m.Version+1 {
				t.Fatalf("stop failure: %s %q v%d %v", failed.State, failed.Error, failed.Version, err)
			}
			if _, err := s.SetState("blocked", w.ID, "running"); statusOf(err) != 409 {
				t.Fatal("source unlocked", err)
			}
			if err := migrationCapacity([]Migration{failed, {State: MigrationExporting}}); err != nil {
				t.Fatal("failed stop still occupies a migration slot", err)
			}
			confirmStop := func() {
				t.Helper()
				if _, err := s.Report(m.SourceNodeID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
					t.Fatal(err)
				}
			}
			if recovered {
				confirmStop()
				if items, err := s.MigrationAssignments(m.SourceNodeID); err != nil || len(items) != 0 {
					t.Fatal("export before retry", items, err)
				}
			}
			retry, err := s.RetryMigration(m.ID)
			if err != nil || retry.State != MigrationSourceStopping || retry.Error != "" {
				t.Fatal(retry.State, retry.Error, err)
			}
			if !recovered {
				if items, err := s.MigrationAssignments(m.SourceNodeID); err != nil || len(items) != 0 {
					t.Fatal("export before stop", items, err)
				}
				confirmStop()
			}
			items, err := s.MigrationAssignments(m.SourceNodeID)
			if err != nil || len(items) != 1 || items[0].ID != m.ID || items[0].State != MigrationExporting || items[0].Source.Revision != w.Revision {
				t.Fatal("missing stopped snapshot", items, err)
			}
			data := bytes.Repeat([]byte("archive"), 300)
			if err := s.PutMigrationChunk(m.ID, m.SourceNodeID, MigrationChunk{Data: data}); err != nil {
				t.Fatal(err)
			}
			for _, node := range []string{m.SourceNodeID, m.TargetNodeID} {
				if _, err := s.CompleteMigrationStep(m.ID, node, int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Report(m.TargetNodeID, w.ID, Report{Revision: m.Target.Revision, State: "running"}); err != nil {
				t.Fatal(err)
			}
			if done, err := s.Migration(m.ID); err != nil || done.State != MigrationCompleted {
				t.Fatal(done.State, err)
			}
		})
	}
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

func TestMigrationShorterRetryRequiresMatchingDigest(t *testing.T) {
	s, m := exportingMigration(t)
	old := bytes.Repeat([]byte("x"), 2048)
	retry := old[:1024]
	for _, data := range [][]byte{old, retry} {
		if err := s.PutMigrationChunk(m.ID, m.SourceNodeID, MigrationChunk{Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	size := int64(len(retry))
	if _, err := s.CompleteMigrationStep(m.ID, m.SourceNodeID, size, digest(string(old))); statusOf(err) != 409 {
		t.Fatalf("mismatched digest should reject completion: %v", err)
	}
	if stored, err := os.ReadFile(s.migrationArchive(m.ID)); err != nil || !bytes.Equal(stored, old) {
		t.Fatalf("rejected receipt changed archive: size=%d err=%v", len(stored), err)
	}
	if _, err := s.CompleteMigrationStep(m.ID, m.SourceNodeID, size, digest(string(retry))); err != nil {
		t.Fatal(err)
	}
	if stored, err := os.ReadFile(s.migrationArchive(m.ID)); err != nil || !bytes.Equal(stored, retry) {
		t.Fatalf("verified archive retained stale data: size=%d err=%v", len(stored), err)
	}
	chunk, err := s.GetMigrationChunk(m.ID, m.TargetNodeID, 0)
	if err != nil || chunk.Size != size || !bytes.Equal(chunk.Data, retry) {
		t.Fatalf("unexpected target archive: size=%d err=%v", chunk.Size, err)
	}
}

func TestSamePortMigrationUsesTargetPoolAndLatestHost(t *testing.T) {
	s, _ := fixture(t)
	source, _ := nodeFixture(t, s, 2)
	target, _ := nodeFixture(t, s, 2)
	start, end := 11111, 11112
	if _, err := s.patchNode(target.ID, nodePatch{PortStart: &start, PortEnd: &end}); err != nil {
		t.Fatal(err)
	}
	spec := specFixture(source)
	spec.Ports = []Port{{SamePort: true}}
	w, err := s.CreateWorkload("dynamic", spec)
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
	if m.Source.Spec.Env["SERVER_PORT"] != "25000" || m.Target.Spec.Env["SERVER_PORT"] != "11111" {
		t.Fatal("wrong migration environment")
	}
	if _, err = s.patchNode(target.ID, nodePatch{PortStart: &end}); statusOf(err) != 409 {
		t.Fatal("lost target reservation", err)
	}
	host := "moved.example"
	if _, err = s.patchNode(target.ID, nodePatch{PublicHost: &host}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(source.ID, w.ID, Report{Revision: w.Revision + 1, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrationAssignments(source.ID); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("archive"), 300)
	if err = s.PutMigrationChunk(m.ID, source.ID, MigrationChunk{Data: data}); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{source.ID, target.ID} {
		if _, err = s.CompleteMigrationStep(m.ID, node, int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))); err != nil {
			t.Fatal(err)
		}
	}
	items, err := s.Workloads("")
	if err != nil || len(items) != 1 || items[0].PublicHost != host || items[0].Spec.Ports[0] != (Port{SamePort: true, Protocol: "tcp", HostPort: start, ContainerPort: start}) {
		t.Fatal("incorrect migration cutover", items, err)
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

func TestMigrationRejectsLegacyImageBeforeStopping(t *testing.T) {
	s, _ := fixture(t)
	source, _ := nodeFixture(t, s, 2)
	target, _ := nodeFixture(t, s, 2)
	w, err := s.CreateWorkload("legacy", specFixture(source))
	if err != nil {
		t.Fatal(err)
	}
	w, err = s.Report(source.ID, w.ID, Report{Revision: w.Revision, State: "running"})
	if err != nil {
		t.Fatal(err)
	}
	// 模拟启用摘要约束前已持久化的实例。
	w.Spec.Image = "alpine:3.21"
	if err = s.store.db.Update(func(tx *bolt.Tx) error { return put(tx, "workloads", w.ID, w) }); err != nil {
		t.Fatal(err)
	}
	_, err = s.StartMigration(MigrationRequest{WorkloadID: w.ID, SourceNodeID: source.ID, TargetNodeID: target.ID, Revision: w.Revision, RequestID: "move"})
	if statusOf(err) != 409 {
		t.Fatalf("expected conflict for legacy image, got %v", err)
	}
	current, err := s.Workload(w.ID)
	if err != nil || current.DesiredState != "running" || current.Revision != w.Revision {
		t.Fatal("source changed before rejection", current, err)
	}
	if items, err := s.WorkloadMigrations(w.ID); err != nil || len(items) != 0 {
		t.Fatal("rejected migration locked the workload", items, err)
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
