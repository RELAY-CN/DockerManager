package control

import "testing"

func TestStopPreemptsUnconfirmedUpgrade(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 4)
	w, _ := s.CreateWorkload("create", specFixture(n))
	s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"})
	w, err := s.SetResources("upgrade", w.ID, Resources{CPUMillis: 2000, MemoryMiB: 1024})
	if err != nil {
		t.Fatal(err)
	}
	stopped, err := s.SetState("expired", w.ID, "stopped")
	if err != nil || stopped.Revision != w.Revision+1 || stopped.DesiredState != "stopped" {
		t.Fatalf("stop blocked: %+v %v", stopped, err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"}); statusOf(err) != 409 {
		t.Fatalf("stale upgrade acknowledged: %v", err)
	}
	if _, err = s.SetState("start", w.ID, "running"); statusOf(err) != 409 {
		t.Fatalf("unconfirmed stop overtaken: %v", err)
	}
}

func TestCancelFencesLateCreateAndWaitsForDeletion(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	spec := specFixture(n)
	result, err := s.CancelCreation("never-issued")
	if err != nil || !result.Deleted {
		t.Fatalf("cancel absent: %+v %v", result, err)
	}
	if _, err = s.CreateWorkload("never-issued", spec); statusOf(err) != 409 {
		t.Fatalf("late create allowed: %v", err)
	}
	w, err := s.CreateWorkload("issued", spec)
	if err != nil {
		t.Fatal(err)
	}
	result, err = s.CancelCreation("issued")
	if err != nil || result.Deleted || result.WorkloadID != w.ID {
		t.Fatalf("must await deletion: %+v %v", result, err)
	}
	current, _ := s.Workload(w.ID)
	if _, err = s.Report(n.ID, w.ID, Report{Revision: current.Revision, State: "deleted"}); err != nil {
		t.Fatal(err)
	}
	result, err = s.CancelCreation("issued")
	if err != nil || !result.Deleted {
		t.Fatalf("confirmed cancel: %+v %v", result, err)
	}
}

func TestUpgradeReservesCapacityAndPreservesCreationIdentity(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 4)
	w, _ := s.CreateWorkload("create", specFixture(n))
	if _, err := s.SetResources("upgrade", w.ID, Resources{CPUMillis: 3000, MemoryMiB: 1024}); statusOf(err) != 409 {
		t.Fatalf("pending upgrade accepted: %v", err)
	}
	s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"})
	updated, err := s.SetResources("upgrade", w.ID, Resources{CPUMillis: 3000, MemoryMiB: 1024})
	if err != nil || updated.Spec.CPUMillis != 1000 || updated.Resources.CPUMillis != 3000 {
		t.Fatalf("upgrade: %+v %v", updated, err)
	}
	second := specFixture(n)
	second.CPUMillis = 2000
	if _, err = s.CreateWorkload("other", second); statusOf(err) != 409 {
		t.Fatalf("upgrade reservation lost: %v", err)
	}
	replayed, err := s.SetResources("upgrade", w.ID, Resources{CPUMillis: 3000, MemoryMiB: 1024})
	if err != nil || replayed.Revision != updated.Revision {
		t.Fatalf("upgrade replay: %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: updated.Revision, State: "running"}); statusOf(err) != 409 {
		t.Fatalf("old agent falsely confirmed upgrade: %v", err)
	}
	wrong := Resources{CPUMillis: 1000, MemoryMiB: 512}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: updated.Revision, State: "running", Resources: &wrong}); statusOf(err) != 409 {
		t.Fatalf("wrong limits confirmed: %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: updated.Revision, State: "running", Resources: updated.Resources}); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeRejectsLegacyAgentBeforeReservation(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 4)
	w, _ := s.CreateWorkload("create", specFixture(n))
	s.Report(n.ID, w.ID, Report{Revision: 1, State: "running"})
	s.Heartbeat(n.ID, true, false, false, false)
	if _, err := s.SetResources("upgrade", w.ID, Resources{CPUMillis: 2000, MemoryMiB: 1024}); statusOf(err) != 422 {
		t.Fatalf("legacy agent upgrade accepted: %v", err)
	}
	current, _ := s.Workload(w.ID)
	if current.Resources != nil || current.Revision != 1 {
		t.Fatal("rejected upgrade changed reservation")
	}
}

func TestRejectedUpgradeCannotExecuteAfterCapacityReturns(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 4)
	w, _ := s.CreateWorkload("create", specFixture(n))
	s.Report(n.ID, w.ID, Report{Revision: 1, State: "running"})
	other, _ := s.CreateWorkload("other", specFixture(n))
	target := Resources{CPUMillis: 4000, MemoryMiB: 1024}
	if _, err := s.SetResources("upgrade", w.ID, target); statusOf(err) != 422 {
		t.Fatalf("expected fenced rejection: %v", err)
	}
	other, _ = s.SetState("delete", other.ID, "deleted")
	s.Report(n.ID, other.ID, Report{Revision: other.Revision, State: "deleted"})
	if _, err := s.SetResources("upgrade", w.ID, target); statusOf(err) != 422 {
		t.Fatalf("refunded request executed: %v", err)
	}
	if _, err := s.SetResources("new-payment", w.ID, target); err != nil {
		t.Fatal(err)
	}
}

func TestCreationDoesNotSelectLegacyAgent(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 4)
	s.Heartbeat(n.ID, true, false, false, false)
	if _, err := s.CreateWorkload("create", specFixture(n)); statusOf(err) != 409 {
		t.Fatalf("legacy node selected: %v", err)
	}
}
