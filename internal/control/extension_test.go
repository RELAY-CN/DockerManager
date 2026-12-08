package control

import (
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestCommandQueuePersistsAndIsIdempotent(t *testing.T) {
	s, path := fixture(t)
	now := time.Now().UTC()
	req := CommandRequest{Kind: CommandKindFile, WorkloadID: "w1", NodeID: "n1", Revision: 2, RequestID: "req-1", ExpiresAt: now.Add(50 * time.Second), Payload: []byte("payload")}
	first, err := s.EnqueueCommand(req)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.EnqueueCommand(req)
	if err != nil || replay.ID != first.ID {
		t.Fatalf("expected idempotent replay: %+v %v", replay, err)
	}
	if _, err = s.EnqueueCommand(CommandRequest{Kind: CommandKindConsole, WorkloadID: "w1", NodeID: "n1", Revision: 2, RequestID: "req-1", ExpiresAt: req.ExpiresAt}); statusOf(err) != 409 {
		t.Fatalf("expected request conflict, got %v", err)
	}
	claimed, err := s.ClaimCommand("n1")
	if err != nil || claimed.Status != CommandClaimed {
		t.Fatalf("claim failed: %+v %v", claimed, err)
	}
	if _, err = s.CompleteCommand(claimed.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if err = s.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	loaded, err := NewService(reopened).Command(first.ID)
	if err != nil || loaded.Status != CommandCompleted {
		t.Fatalf("persisted command missing: %+v %v", loaded, err)
	}
}

func TestCommandFIFOExpiryAndReceiptReplay(t *testing.T) {
	s, _ := fixture(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	// 显式反转随机 ID 的字典序，不能把碰巧 FIFO 当作保证。
	first := Command{ID: "z", Kind: CommandKindConsole, NodeID: "n", WorkloadID: "w", Revision: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute), Status: CommandQueued}
	second := first
	second.ID, second.CreatedAt = "a", now.Add(time.Second)
	if err := s.store.db.Update(func(tx *bolt.Tx) error {
		if err := ensureExtensionBuckets(tx); err != nil {
			return err
		}
		if err := put(tx, commandsBucket, first.ID, first); err != nil {
			return err
		}
		return put(tx, commandsBucket, second.ID, second)
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ClaimCommand("n")
	if err != nil || got.ID != first.ID {
		t.Fatalf("want first command, got %+v %v", got, err)
	}
	if _, err = s.CompleteCommandWithResult(got.ID, true, "", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CompleteCommandWithResult(got.ID, true, "", []byte("ok")); err != nil {
		t.Fatalf("lost receipt replay: %v", err)
	}
	if _, err = s.CompleteCommandWithResult(got.ID, true, "", []byte("different")); statusOf(err) != 409 {
		t.Fatalf("conflicting receipt: %v", err)
	}
	got, err = s.ClaimCommand("n")
	if err != nil || got.ID != second.ID {
		t.Fatalf("second claim: %+v %v", got, err)
	}
	now = now.Add(2 * time.Minute)
	got, err = s.Command(second.ID)
	if err != nil || got.Status != CommandExpired {
		t.Fatalf("claimed command must expire without replay: %+v %v", got, err)
	}
	if _, err = s.ClaimCommand("n"); statusOf(err) != 404 {
		t.Fatalf("expired mutation replayed: %v", err)
	}
}

func TestMigrationRequiresStopReservationAndVerifiedCutover(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	w, err := s.CreateWorkload("migration-workload", specFixture(n))
	if err != nil {
		t.Fatal(err)
	}
	target, _ := nodeFixture(t, s, 2)
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"}); err != nil {
		t.Fatal(err)
	}
	req := MigrationRequest{WorkloadID: w.ID, SourceNodeID: n.ID, TargetNodeID: target.ID, Revision: w.Revision, RequestID: "migration-1"}
	m, err := s.StartMigration(req)
	if err != nil || m.State != MigrationSourceStopping {
		t.Fatalf("start failed: %+v %v", m, err)
	}
	if replay, err := s.StartMigration(req); err != nil || replay.ID != m.ID {
		t.Fatalf("migration replay: %+v %v", replay, err)
	}
	if _, err = s.SetState("restart-during-migration", w.ID, "running"); statusOf(err) != 409 {
		t.Fatal("migration must fence power", err)
	}
	if _, err = s.CompleteMigrationStep(m.ID, target.ID, 1024, "fake"); statusOf(err) != 409 {
		t.Fatal("cutover without archive", err)
	}
	items, err := s.MigrationAssignments(n.ID)
	if err != nil || len(items) != 0 {
		t.Fatal("must await source stop", items, err)
	}
	stopped, _ := s.Workload(w.ID)
	if _, err = s.Report(n.ID, w.ID, Report{Revision: stopped.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	items, err = s.MigrationAssignments(n.ID)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	if err = s.FailMigration(m.ID, n.ID, "disk full"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetState("restart-failed-migration", w.ID, "running"); statusOf(err) != 409 {
		t.Fatal("failure must retain fence", err)
	}
	if m, err = s.RetryMigration(m.ID); err != nil || m.State != MigrationExporting {
		t.Fatal(m, err)
	}
}
