package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	if b, e := s.finishBackup(a.ID, n.ID, done); e != nil || b.State != "COMPLETED" {
		t.Fatalf("idempotent completion failed: %+v %v", b, e)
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
	if replay, e := s.finishBackup(b.ID, n.ID, done); e != nil || replay.State != "RESTORING" {
		t.Fatalf("restore staging replay failed: %+v %v", replay, e)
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

func TestBackupRetryTruncatesPreviousArchiveTail(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 3)
	spec := specFixture(n)
	spec.BackupLimit = 1
	if _, err := s.heartbeat(n.ID, true, true, true, true, storageCapabilities{backups: true}, nil); err != nil {
		t.Fatal(err)
	}
	w, err := s.CreateWorkload("retry", spec)
	if err != nil {
		t.Fatal(err)
	}
	w, err = s.SetState("stop", w.ID, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	b, err := s.startBackup(w.ID, backupRequest{Action: "create", RequestID: "retry", Revision: w.Revision})
	if err != nil {
		t.Fatal(err)
	}
	oldArchive := bytes.Repeat([]byte("x"), 2048)
	if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Data: oldArchive[:1024]}); err != nil {
		t.Fatal(err)
	}
	if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Offset: 1024, Data: oldArchive[1024:]}); err != nil {
		t.Fatal(err)
	}

	newArchive := oldArchive[:1024]
	if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Data: newArchive}); err != nil {
		t.Fatal(err)
	}
	_, err = s.finishBackup(b.ID, n.ID, backupReceipt{
		State:  "SAVING",
		Size:   int64(len(newArchive)),
		SHA256: digest(string(newArchive)),
	})
	if err != nil {
		t.Fatalf("shorter retry should replace the prior archive: %v", err)
	}
	info, err := os.Stat(s.backupArchive(b.ID))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len(newArchive)) {
		t.Fatalf("stale archive tail remains: got %d bytes, want %d", info.Size(), len(newArchive))
	}
}

func TestBackupCompletionReplayHTTP(t *testing.T) {
	for _, action := range []string{"create", "restore_staging", "restore"} {
		t.Run(action, func(t *testing.T) {
			s, path := fixture(t)
			n, token := nodeFixture(t, s, 2)
			_, otherToken := nodeFixture(t, s, 1)
			if _, err := s.heartbeat(n.ID, true, true, true, true, storageCapabilities{backups: true}, nil); err != nil {
				t.Fatal(err)
			}
			spec := specFixture(n)
			spec.BackupLimit = 3
			w, err := s.CreateWorkload("replay", spec)
			if err != nil {
				t.Fatal(err)
			}
			w, err = s.SetState("stop", w.ID, "stopped")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
				t.Fatal(err)
			}
			b, err := s.startBackup(w.ID, backupRequest{Action: "create", RequestID: "source", Revision: w.Revision})
			if err != nil {
				t.Fatal(err)
			}
			data := bytes.Repeat([]byte("x"), 1024)
			if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Data: data}); err != nil {
				t.Fatal(err)
			}
			receipt := backupReceipt{State: "SAVING", Size: int64(len(data)), SHA256: digest(string(data))}
			b, err = s.finishBackup(b.ID, n.ID, receipt)
			if err != nil {
				t.Fatal(err)
			}
			if action != "create" {
				b, err = s.startBackup(w.ID, backupRequest{Action: "restore", BackupID: b.ID, RequestID: "restore", Revision: w.Revision})
				if err != nil {
					t.Fatal(err)
				}
				rollback := bytes.Repeat([]byte("y"), 2048)
				if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Data: rollback}); err != nil {
					t.Fatal(err)
				}
				staged := backupReceipt{State: "SAVING", Size: int64(len(rollback)), SHA256: digest(string(rollback))}
				if b, err = s.finishBackup(b.ID, n.ID, staged); err != nil {
					t.Fatal(err)
				}
				if action == "restore_staging" {
					receipt = staged
				} else {
					receipt.State = "RESTORING"
					b, err = s.finishBackup(b.ID, n.ID, receipt)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			cfg := HTTPConfig{AdminToken: strings.Repeat("a", 32), ServiceToken: strings.Repeat("s", 32), PublicURL: "https://panel.example"}
			h, err := Handler(s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			request := func(value backupReceipt, credential string) *http.Request {
				t.Helper()
				body, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest("POST", "https://panel.example/api/v1/agent/backups/"+b.ID+"/complete", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				signNodeTest(t, h, req, credential, body, s.now())
				return req
			}
			oldEpoch := request(receipt, token)
			if err = s.store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			s = NewService(store)
			h, err = Handler(s, cfg)
			if err != nil {
				t.Fatal(err)
			}
			post := func(value backupReceipt, credential string) *httptest.ResponseRecorder {
				t.Helper()
				return serveNode(h, request(value, credential))
			}
			if response := serveNode(h, oldEpoch); response.Code != 401 || response.Header().Get("X-DM-Epoch") == "" {
				t.Fatalf("old process signature accepted: %d", response.Code)
			}
			// 业务幂等不放宽签名防重放。每次合法重试必须使用新的 nonce。
			accepted := request(receipt, token)
			replayed := request(receipt, token)
			replayed.Header = accepted.Header.Clone()
			if response := serveNode(h, accepted); response.Code != 200 {
				t.Fatalf("fresh receipt rejected: %d %s", response.Code, response.Body.String())
			}
			if response := serveNode(h, replayed); response.Code != 401 {
				t.Fatalf("signature reused: %d", response.Code)
			}
			tampered := request(receipt, token)
			tampered.Body = http.NoBody
			if response := serveNode(h, tampered); response.Code != 401 {
				t.Fatalf("unsigned receipt body accepted: %d", response.Code)
			}
			// 中间回执保留原锁，最终回执不能释放新任务的锁，均不能重新打开归档。
			next := b
			if action != "restore_staging" {
				next, err = s.startBackup(w.ID, backupRequest{Action: "create", RequestID: "next", Revision: w.Revision})
				if err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				response := post(receipt, token)
				if response.Code != 200 {
					t.Fatalf("completion replay: %d %s", response.Code, response.Body.String())
				}
				var actual backup
				if err := json.Unmarshal(response.Body.Bytes(), &actual); err != nil || actual != b {
					t.Fatalf("persisted result changed: %+v %v", actual, err)
				}
			}
			for _, field := range []string{"state", "size", "hash", "error", "rollback"} {
				bad := receipt
				switch field {
				case "state":
					bad.State = "COMPLETED"
				case "size":
					bad.Size++
				case "hash":
					bad.SHA256 = strings.Repeat("0", 64)
				case "error":
					bad.Error = "restore_failed"
				case "rollback":
					if action != "restore" {
						continue
					}
					bad.State, bad.Size, bad.SHA256 = "SAVING", b.Size, b.SHA256
				}
				if response := post(bad, token); response.Code != 409 {
					t.Fatalf("accepted %s replay: %d %s", field, response.Code, response.Body.String())
				}
			}
			if response := post(receipt, otherToken); response.Code != 404 {
				t.Fatalf("other node replay: %d", response.Code)
			}
			active, err := s.backupAssignments(n.ID)
			if err != nil || len(active) != 1 || active[0].ID != next.ID {
				t.Fatalf("new assignment changed: %+v %v", active, err)
			}
			if _, err := s.SetState("start-after-replay", w.ID, "running"); statusOf(err) != 409 {
				t.Fatalf("replay released workload lock: %v", err)
			}
			if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Data: data}); statusOf(err) != 409 {
				t.Fatalf("completed archive reopened: %v", err)
			}
			if err = verifyArchiveFile(s.backupArchive(b.ID), b.Size, b.SHA256); err != nil {
				t.Fatal(err)
			}
			if action == "restore_staging" {
				if chunk, err := s.getBackupChunk(b.ID, n.ID, 0); err != nil || !bytes.Equal(data, chunk.Data) {
					t.Fatalf("restore source changed: %+v %v", chunk, err)
				}
				finished := backupReceipt{State: "RESTORING", Size: b.TargetSize, SHA256: b.TargetSHA256}
				if response := post(finished, token); response.Code != 200 {
					t.Fatalf("restore could not finish after staging replay: %d %s", response.Code, response.Body.String())
				}
				if active, err := s.backupAssignments(n.ID); err != nil || len(active) != 0 {
					t.Fatalf("finished restore remained locked: %+v %v", active, err)
				}
			}
		})
	}
}

func TestDeleteBackupHTTPReplay(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 1)
	if _, err := s.heartbeat(n.ID, true, true, true, true, storageCapabilities{backups: true}, nil); err != nil {
		t.Fatal(err)
	}
	spec := specFixture(n)
	spec.BackupLimit = 1
	w, err := s.CreateWorkload("delete-replay", spec)
	if err != nil {
		t.Fatal(err)
	}
	w, err = s.SetState("stop", w.ID, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "stopped"}); err != nil {
		t.Fatal(err)
	}
	b, err := s.startBackup(w.ID, backupRequest{Action: "create", RequestID: "first", Revision: w.Revision})
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("x"), 1024)
	if err = s.putBackupChunk(b.ID, n.ID, MigrationChunk{Data: data}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.finishBackup(b.ID, n.ID, backupReceipt{State: "SAVING", Size: int64(len(data)), SHA256: digest(string(data))}); err != nil {
		t.Fatal(err)
	}

	cfg := HTTPConfig{AdminToken: strings.Repeat("a", 32), ServiceToken: strings.Repeat("s", 32), PublicURL: "https://panel.example"}
	h, err := Handler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		req := httptest.NewRequest(http.MethodDelete, "https://panel.example/api/v1/workloads/"+w.ID+"/backups/"+b.ID, nil)
		req.Header.Set("Authorization", "Bearer "+cfg.ServiceToken)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		if response.Code != http.StatusOK {
			t.Fatalf("backup deletion replay returned %d: %s", response.Code, response.Body.String())
		}
		var result map[string]bool
		if err = json.Unmarshal(response.Body.Bytes(), &result); err != nil || !result["ok"] {
			t.Fatalf("backup deletion replay was not confirmed: %+v %v", result, err)
		}
	}
	if _, err = os.Stat(s.backupArchive(b.ID)); !os.IsNotExist(err) {
		t.Fatalf("deleted backup archive still exists: %v", err)
	}
}
