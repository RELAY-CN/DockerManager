package control

import "testing"

func TestRestartAndKillIntents(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	w, err := s.CreateWorkload("power", specFixture(n))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetState("restart-early", w.ID, "restart"); statusOf(err) != 409 {
		t.Fatalf("restart before confirmed running must conflict, got %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"}); err != nil {
		t.Fatal(err)
	}
	restarted, err := s.SetState("restart-1", w.ID, "restart")
	if err != nil {
		t.Fatal(err)
	}
	if restarted.DesiredState != "running" || restarted.Revision != w.Revision+1 || restarted.RestartRevision != restarted.Revision {
		t.Fatalf("unexpected restart intent: %+v", restarted)
	}
	if replay, err := s.SetState("restart-1", w.ID, "restart"); err != nil || replay.Revision != restarted.Revision {
		t.Fatalf("idempotent replay must not bump revision: %+v %v", replay, err)
	}
	killed, err := s.SetState("kill-1", w.ID, "kill")
	if err != nil {
		t.Fatal(err)
	}
	if killed.DesiredState != "stopped" || killed.ForceStopRevision != killed.Revision || killed.Revision != restarted.Revision+1 {
		t.Fatalf("unexpected kill intent: %+v", killed)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: killed.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	again, err := s.SetState("kill-2", w.ID, "kill")
	if err != nil || again.Revision != killed.Revision {
		t.Fatalf("kill of a confirmed stopped workload must be a no-op: %+v %v", again, err)
	}
}

func TestPowerActionsRequireAgentCapability(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	w, err := s.CreateWorkload("legacy", specFixture(n))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Heartbeat(n.ID, true, true, true, false); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"restart", "kill"} {
		if _, err = s.SetState("legacy-"+action, w.ID, action); statusOf(err) != 409 {
			t.Fatalf("%s on legacy agent must conflict, got %v", action, err)
		}
	}
	if _, err = s.SetState("bogus", w.ID, "pause"); statusOf(err) != 400 {
		t.Fatalf("unknown state must be invalid, got %v", err)
	}
}
