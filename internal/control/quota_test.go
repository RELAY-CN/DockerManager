package control

import "testing"

func TestDiskReservationAndConfirmation(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 3)
	spec := specFixture(n)
	spec.DiskMiB = 64
	if _, e := s.CreateWorkload("legacy", spec); e == nil {
		t.Fatal("legacy node admitted disk")
	}
	if _, e := s.heartbeat(n.ID, true, true, true, true, storageCapabilities{disk: 100}, nil); e != nil {
		t.Fatal(e)
	}
	w, e := s.CreateWorkload("disk", spec)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.CreateWorkload("more", spec); e == nil {
		t.Fatal("oversold disk")
	}
	nodes, e := s.Nodes()
	if e != nil || nodes[0].UsedDisk != 64 {
		t.Fatal(nodes, e)
	}
	report := Report{State: "running", Revision: w.Revision}
	if _, e = s.Report(n.ID, w.ID, report); e == nil {
		t.Fatal("missing quota proof")
	}
	report.DiskMiB = 63
	if _, e = s.Report(n.ID, w.ID, report); e == nil {
		t.Fatal("wrong quota proof")
	}
	report.DiskMiB = 64
	if _, e = s.Report(n.ID, w.ID, report); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Heartbeat(n.ID, true, true, true, true); e != nil {
		t.Fatal(e)
	}
	nodes, e = s.Nodes()
	if e != nil || nodes[0].DiskMiB != 0 {
		t.Fatal("downgraded capacity", e)
	}
	if _, e = s.CreateWorkload("free", specFixture(n)); e != nil {
		t.Fatal("legacy plan failed", e)
	}
}
