package control

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupLifecycle(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 3)
	spec := specFixture(n)
	spec.BackupLimit = 1
	if _, err := s.CreateWorkload("old", spec); err == nil {
		t.Fatal("legacy agent accepted backup plan")
	}
	if _, err := s.heartbeat(n.ID, true, true, true, true, storageCapabilities{backups: true}, nil); err != nil {
		t.Fatal(err)
	}
	w, err := s.CreateWorkload("new", spec)
	if err != nil {
		t.Fatal(err)
	}
	r := backupRequest{Action: "create", RequestID: "first", Revision: w.Revision}
	if _, err := s.startBackup(w.ID, r); err == nil {
		t.Fatal("running backup")
	}
	w, err = s.SetState("stop", w.ID, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	r.Revision = w.Revision
	if _, err = s.startBackup(w.ID, r); err == nil {
		t.Fatal("unconfirmed stop")
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.startBackup(w.ID, r)
	if err != nil {
		t.Fatal(err)
	}
	if b, e := s.startBackup(w.ID, r); e != nil || b.ID != a.ID {
		t.Fatal("replay", e)
	}
	if _, e := s.SetState("start", w.ID, "running"); e == nil {
		t.Fatal("unlocked during backup")
	}
	if _, e := s.EnqueueWorkloadCommand(CommandRequest{WorkloadID: w.ID, NodeID: n.ID, Revision: w.Revision, Kind: CommandKindFile, RequestID: "file", ExpiresAt: s.now().Add(time.Second)}); e == nil {
		t.Fatal("file command while locked")
	}
	data := bytes.Repeat([]byte("x"), 1024)
	c := MigrationChunk{Data: data}
	if e := s.putBackupChunk(a.ID, "wrong", c); e != errNotFound {
		t.Fatal(e)
	}
	for range 2 {
		if e := s.putBackupChunk(a.ID, n.ID, c); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := s.finishBackup(a.ID, n.ID, backupReceipt{State: "SAVING", Size: 1024, SHA256: digest("wrong")}); e == nil {
		t.Fatal("checksum mismatch accepted")
	}
	done := backupReceipt{State: "SAVING", Size: 1024, SHA256: digest(string(data))}
	if b, e := s.finishBackup(a.ID, n.ID, done); e != nil || b.State != "COMPLETED" {
		t.Fatal(b, e)
	}
	r.RequestID = "full"
	if _, e := s.startBackup(w.ID, r); e == nil {
		t.Fatal("exceeded plan")
	}
	r.Action = "restore"
	r.BackupID = a.ID
	b, e := s.startBackup(w.ID, r)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := s.getBackupChunk(b.ID, n.ID, 0); e == nil {
		t.Fatal("download before rollback copy")
	}
	if e := s.putBackupChunk(b.ID, n.ID, c); e != nil {
		t.Fatal(e)
	}
	if b, e = s.finishBackup(b.ID, n.ID, done); e != nil || b.State != "RESTORING" {
		t.Fatal(b, e)
	}
	if _, e = s.finishBackup(b.ID, n.ID, backupReceipt{State: "SAVING", Error: "archive_failed"}); e == nil {
		t.Fatal("late failure released lock")
	}
	if _, e = s.getBackupChunk(b.ID, "other", 0); e != errNotFound {
		t.Fatal(e)
	}
	if got, e := s.getBackupChunk(b.ID, n.ID, 0); e != nil || !bytes.Equal(data, got.Data) {
		t.Fatal(got, e)
	}
	if e := s.deleteBackup(w.ID, a.ID); e == nil {
		t.Fatal("deleted active restore source")
	}
	done.State = "RESTORING"
	if _, e = s.finishBackup(b.ID, n.ID, done); e != nil {
		t.Fatal(e)
	}
	// 模拟存储端拒绝 unlink。记录仍须可见，以便重试删除。
	name := s.backupArchive(a.ID)
	if e = os.Rename(name, name+".held"); e != nil {
		t.Fatal(e)
	}
	if e = os.Mkdir(name, 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(name, "occupied"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	if e = s.deleteBackup(w.ID, a.ID); e == nil {
		t.Fatal("reported deletion despite storage failure")
	}
	if items, e := s.workloadBackups(w.ID); e != nil || len(items) != 2 {
		t.Fatal("lost archive metadata", items, e)
	}
	if e = os.Rename(name, name+".blocked"); e != nil {
		t.Fatal(e)
	}
	if e = os.Rename(name+".held", name); e != nil {
		t.Fatal(e)
	}
	if e := s.deleteBackup(w.ID, a.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(s.backupArchive(a.ID)); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	if list, e := s.workloadBackups(w.ID); e != nil || len(list) != 1 || list[0].SHA256 != done.SHA256 || list[0].Action != "restore" {
		t.Fatal(list, e)
	}
	r = backupRequest{Action: "create", RequestID: "partial", Revision: w.Revision}
	partial, e := s.startBackup(w.ID, r)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.putBackupChunk(partial.ID, n.ID, c); e != nil {
		t.Fatal(e)
	}
	if _, e = s.finishBackup(partial.ID, n.ID, backupReceipt{State: "SAVING", Error: "archive_failed"}); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(s.backupArchive(partial.ID)); !os.IsNotExist(e) {
		t.Fatal("failed archive retained", e)
	}
	if _, e := s.SetState("start", w.ID, "running"); e != nil {
		t.Fatal(e)
	}
}
