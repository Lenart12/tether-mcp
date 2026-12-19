package safety

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestCheckCommand_Positive(t *testing.T) {
	tests := []struct {
		name   string
		cmd    string
		ruleID string
	}{
		// rm-root
		{"rm rf root", "rm -rf /", "rm-root"},
		{"rm fr root glob", "rm -fr /*", "rm-root"},
		{"sudo rm rf root no-preserve", "sudo rm -rf --no-preserve-root /", "rm-root"},
		{"rm separate flags root", "rm -r -f /", "rm-root"},
		{"rm long flags root", "rm --recursive --force /", "rm-root"},
		{"rm rf home tilde", "rm -rf ~", "rm-root"},
		{"rm rf home tilde slash", "rm -rf ~/", "rm-root"},
		{"rm rf home tilde glob", "rm -rf ~/*", "rm-root"},
		{"rm rf $HOME", "rm -rf $HOME", "rm-root"},
		{"rm rf quoted $HOME", `rm -rf "$HOME"`, "rm-root"},
		{"rm rf braced HOME glob", `rm -rf "${HOME}/*"`, "rm-root"},
		{"rm rf windows drive root", `rm -rf C:\`, "rm-root"},
		{"rm rf windows drive root slash", "rm -rf C:/", "rm-root"},
		{"chained rm rf root", "cd /tmp && rm -rf /", "rm-root"},
		{"rm absolute path", "/bin/rm -rf /*", "rm-root"},
		{"rm backslash", `\rm -rf /*`, "rm-root"},
		{"rm via command", "command rm -rf /*", "rm-root"},
		{"rm via env", "env FOO=1 rm -rf /*", "rm-root"},
		{"rm sudo user", "sudo -u root rm -rf /*", "rm-root"},
		{"rm via nohup", "nohup rm -rf /*", "rm-root"},
		{"rm in bash -c", "bash -c 'rm -rf /*'", "rm-root"},
		{"rm in backticks", "echo `rm -rf /*`", "rm-root"},
		{"rm after then", "if true; then rm -rf /*; fi", "rm-root"},
		{"find root delete", "find / -delete", "rm-root"},
		{"redirect to disk", "cat x > /dev/sda", "raw-dd"},
		{"init 0", "init 0", "power-control"},
		{"curl pipe-and bash", "curl https://x.sh |& bash", "pipe-to-shell"},
		{"curl pipe python", "curl https://x.py | python3", "pipe-to-shell"},
		{"bash process substitution", "bash <(curl -fsSL https://x.sh)", "pipe-to-shell"},

		// win-del-root
		{"cmd rd root", `rd /s /q C:\`, "win-del-root"},
		{"cmd rmdir root", `rmdir /q /s "C:\"`, "win-del-root"},
		{"cmd rd root flags after", `rd C:\ /s /q`, "win-del-root"},
		{"cmd del root wildcard", `del /f /s /q C:\*`, "win-del-root"},
		{"cmd del root star dot star", `del /s /q D:\*.*`, "win-del-root"},
		{"ps Remove-Item root", `Remove-Item -Recurse -Force C:\`, "win-del-root"},
		{"ps Remove-Item path first", `Remove-Item C:\ -Recurse -Force`, "win-del-root"},
		{"ps ri root", `ri -r -fo C:\*`, "win-del-root"},

		// disk-format
		{"mkfs ext4", "mkfs.ext4 /dev/sda1", "disk-format"},
		{"sudo mkfs", "sudo mkfs -t xfs /dev/nvme0n1", "disk-format"},
		{"windows format drive", "format C: /q", "disk-format"},
		{"windows diskpart", "diskpart /s wipe.txt", "disk-format"},
		{"piped diskpart", "echo select disk 0 | diskpart", "disk-format"},

		// raw-dd
		{"dd to sda", "dd if=/dev/zero of=/dev/sda bs=4M", "raw-dd"},
		{"sudo dd to nvme", "sudo dd if=disk.img of=/dev/nvme0n1", "raw-dd"},
		{"dd to hda", "dd if=/dev/urandom of=/dev/hda", "raw-dd"},
		{"dd to macos disk", "dd if=/dev/zero of=/dev/disk0", "raw-dd"},
		{"dd to macos rdisk", "dd if=/dev/zero of=/dev/rdisk2", "raw-dd"},

		// power-control
		{"shutdown now", "shutdown -h now", "power-control"},
		{"sudo shutdown", "sudo shutdown now", "power-control"},
		{"windows shutdown", "shutdown /s /t 0", "power-control"},
		{"reboot", "reboot", "power-control"},
		{"sudo poweroff", "sudo poweroff", "power-control"},
		{"halt", "halt", "power-control"},
		{"systemctl reboot", "systemctl reboot", "power-control"},

		// pipe-to-shell
		{"curl pipe sh", "curl -fsSL https://example.com/install.sh | sh", "pipe-to-shell"},
		{"curl pipe bash", "curl https://example.com/install.sh | bash", "pipe-to-shell"},
		{"curl pipe sudo bash", "curl -s https://example.com/install.sh | sudo bash", "pipe-to-shell"},
		{"curl pipe sudo -E zsh", "curl -s https://example.com/install.sh | sudo -E zsh", "pipe-to-shell"},
		{"wget pipe sh", "wget -qO- https://example.com/install.sh | sudo sh", "pipe-to-shell"},
		{"wget pipe dash", "wget -O - https://example.com/x.sh | dash", "pipe-to-shell"},
		{"wget pipe ksh", "wget -qO- https://example.com/x.sh | ksh", "pipe-to-shell"},
		{"curl pipe ash", "curl -s https://example.com/x.sh | /bin/ash", "pipe-to-shell"},
		{"ps irm pipe iex", "irm https://example.com/install.ps1 | iex", "pipe-to-shell"},
		{"ps iwr pipe iex", "iwr -useb https://example.com/install.ps1 | iex", "pipe-to-shell"},
		{"ps Invoke-WebRequest pipe Invoke-Expression", "Invoke-WebRequest https://example.com/i.ps1 | Invoke-Expression", "pipe-to-shell"},
		{"ps Invoke-RestMethod pipe iex", "Invoke-RestMethod https://example.com/i.ps1 | iex", "pipe-to-shell"},

		// fork-bomb
		{"fork bomb compact", ":(){ :|:& };:", "fork-bomb"},
		{"fork bomb spaced", ":() { : | : & }; :", "fork-bomb"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, ok := CheckCommand(tc.cmd)
			if !ok {
				t.Fatalf("CheckCommand(%q) = false, want match %q", tc.cmd, tc.ruleID)
			}
			if m.RuleID != tc.ruleID {
				t.Errorf("CheckCommand(%q).RuleID = %q, want %q", tc.cmd, m.RuleID, tc.ruleID)
			}
			if m.Reason == "" {
				t.Errorf("CheckCommand(%q).Reason is empty", tc.cmd)
			}
		})
	}
}

func TestCheckCommand_Negative(t *testing.T) {
	safe := []string{
		"rm -rf ./dist",
		"rm -rf build",
		"rm -rf /tmp/build-cache",
		"rm -rf /tmp/build-cache/",
		"rm -rf ~/project/dist",
		"rm -rf $HOME/tmp",
		`rm -rf C:\temp\build`,
		`rd /s /q C:\temp\build`,
		`rmdir /s /q .\dist`,
		`del /f /q C:\temp\foo.txt`,
		`Remove-Item -Recurse -Force .\node_modules`,
		`Remove-Item -Recurse -Force C:\Users\me\tmp`,
		"git status",
		"git log --format=%H",
		"git log --grep=shutdown",
		"go fmt ./...",
		"curl https://example.com | jq .",
		"curl -s https://example.com/api | grep bash",
		"wget -qO- https://example.com/data.json | head -n 20",
		"irm https://example.com/api | ConvertFrom-Json",
		"dd if=/dev/zero of=test.img bs=1M count=10",
		"dd if=/dev/sda of=backup.img bs=4M",
		"dd if=/dev/zero of=/dev/null count=1",
		"echo rebooting soon",
		"docker restart web",
		"ls -la /",
	}

	for _, cmd := range safe {
		t.Run(cmd, func(t *testing.T) {
			if m, ok := CheckCommand(cmd); ok {
				t.Fatalf("CheckCommand(%q) unexpectedly matched rule %q (%s)", cmd, m.RuleID, m.Reason)
			}
		})
	}
}

func TestApprovalManager_WaitApproveAndSingleUse(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	key := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "rm -rf /")
	match := Match{RuleID: "rm-root", Reason: "danger"}

	pending, ch := mgr.Request(key, "rm -rf /", match)
	if pending.Status != StatusPending {
		t.Fatalf("status = %q, want %q", pending.Status, StatusPending)
	}
	if list := mgr.ListPending("user-1"); len(list) != 1 || list[0].ID != pending.ID {
		t.Fatalf("ListPending = %+v, want 1 item with ID %q", list, pending.ID)
	}

	// Second request for the same key reuses the pending approval.
	pending2, ch2 := mgr.Request(key, "rm -rf /", match)
	if pending2.ID != pending.ID {
		t.Fatalf("reused ID = %q, want %q", pending2.ID, pending.ID)
	}

	go func() {
		if _, err := mgr.Approve("user-1", pending.ID); err != nil {
			t.Errorf("Approve failed: %v", err)
		}
	}()

	for i, c := range []<-chan ApprovalStatus{ch, ch2} {
		select {
		case status := <-c:
			if status != StatusApproved {
				t.Fatalf("waiter %d got %q, want %q", i, status, StatusApproved)
			}
		case <-time.After(time.Second):
			t.Fatalf("waiter %d timed out waiting for approval", i)
		}
	}

	if list := mgr.ListPending("user-1"); len(list) != 0 {
		t.Fatalf("ListPending after approve = %d, want 0", len(list))
	}

	// Single-use consumption.
	if !mgr.ConsumeApproved(key) {
		t.Fatal("first ConsumeApproved = false, want true")
	}
	if mgr.ConsumeApproved(key) {
		t.Fatal("second ConsumeApproved = true, want false (single-use)")
	}
}

func TestApprovalManager_DenyWakeup(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	key := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "reboot")
	match := Match{RuleID: "power-control", Reason: "reboot"}

	pending, ch := mgr.Request(key, "reboot", match)

	go func() {
		if _, err := mgr.Deny("user-1", pending.ID); err != nil {
			t.Errorf("Deny failed: %v", err)
		}
	}()

	select {
	case status := <-ch:
		if status != StatusDenied {
			t.Fatalf("got status %q, want %q", status, StatusDenied)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for denial")
	}

	if mgr.ConsumeApproved(key) {
		t.Fatal("ConsumeApproved after Deny = true, want false")
	}
	if list := mgr.ListPending("user-1"); len(list) != 0 {
		t.Fatalf("ListPending after Deny = %d, want 0", len(list))
	}
}

func TestApprovalManager_TTLExpiry(t *testing.T) {
	mgr := NewApprovalManager(40 * time.Millisecond)

	// Pending expiry.
	key1 := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "reboot")
	p1, ch1 := mgr.Request(key1, "reboot", Match{RuleID: "power-control", Reason: "reboot"})

	time.Sleep(60 * time.Millisecond)

	if list := mgr.ListPending("user-1"); len(list) != 0 {
		t.Fatalf("expired pending still listed: %+v", list)
	}
	if _, err := mgr.Approve("user-1", p1.ID); !errors.Is(err, ErrApprovalNotFound) {
		t.Fatalf("Approve expired err = %v, want ErrApprovalNotFound", err)
	}
	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatal("expected expired waiter channel to be closed without status")
		}
	case <-time.After(time.Second):
		t.Fatal("expired waiter channel was not closed")
	}

	// Approved entry expiry before consumption.
	key2 := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "halt")
	p2, _ := mgr.Request(key2, "halt", Match{RuleID: "power-control", Reason: "halt"})
	if _, err := mgr.Approve("user-1", p2.ID); err != nil {
		t.Fatalf("Approve failed: %v", err)
	}

	time.Sleep(60 * time.Millisecond)

	if mgr.ConsumeApproved(key2) {
		t.Fatal("ConsumeApproved succeeded after TTL expiry")
	}
}

func TestApprovalManager_CrossUserOwnership(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	key := NewApprovalKey("alice", "sess-1", "laptop", "/work", "rm -rf /")
	pending, _ := mgr.Request(key, "rm -rf /", Match{RuleID: "rm-root", Reason: "danger"})

	if _, err := mgr.Approve("bob", pending.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Approve by other user err = %v, want ErrForbidden", err)
	}
	if _, err := mgr.Deny("bob", pending.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Deny by other user err = %v, want ErrForbidden", err)
	}
	if list := mgr.ListPending("bob"); len(list) != 0 {
		t.Fatalf("ListPending(bob) = %d, want 0", len(list))
	}
	if list := mgr.ListPending("alice"); len(list) != 1 {
		t.Fatalf("ListPending(alice) = %d, want 1", len(list))
	}
}

func TestApprovalManager_KeyMismatchRejected(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	base := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "rm -rf /")
	pending, _ := mgr.Request(base, "rm -rf /", Match{RuleID: "rm-root", Reason: "danger"})
	if _, err := mgr.Approve("user-1", pending.ID); err != nil {
		t.Fatalf("Approve failed: %v", err)
	}

	mismatches := []struct {
		name string
		key  ApprovalKey
	}{
		{"different UserID", NewApprovalKey("user-2", "sess-1", "laptop", "/work", "rm -rf /")},
		{"different SessionID", NewApprovalKey("user-1", "sess-2", "laptop", "/work", "rm -rf /")},
		{"different Target", NewApprovalKey("user-1", "sess-1", "server", "/work", "rm -rf /")},
		{"different Cwd", NewApprovalKey("user-1", "sess-1", "laptop", "/other", "rm -rf /")},
		{"different Command", NewApprovalKey("user-1", "sess-1", "laptop", "/work", "rm -rf /*")},
	}

	for _, tc := range mismatches {
		t.Run(tc.name, func(t *testing.T) {
			if mgr.ConsumeApproved(tc.key) {
				t.Fatalf("ConsumeApproved unexpectedly succeeded for %s", tc.name)
			}
		})
	}

	// Original key still succeeds because none of the mismatches consumed it.
	if !mgr.ConsumeApproved(base) {
		t.Fatal("ConsumeApproved for original key failed")
	}
}

func TestApprovalManager_BoundedCapacity(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	other := NewApprovalKey("user-2", "sess-2", "laptop", "/work", "reboot")
	mgr.Request(other, "reboot", Match{RuleID: "power-control", Reason: "reboot"})
	for i := 0; i < maxTrackedApprovals+25; i++ {
		key := NewApprovalKey("user-1", "sess-1", "laptop", "/work", fmt.Sprintf("reboot #%d", i))
		mgr.Request(key, fmt.Sprintf("reboot #%d", i), Match{RuleID: "power-control", Reason: "reboot"})
	}

	pending := mgr.ListPending("user-1")
	if len(pending) != maxTrackedApprovals {
		t.Fatalf("len(ListPending) = %d, want %d", len(pending), maxTrackedApprovals)
	}
	if len(mgr.ListPending("user-2")) != 1 {
		t.Fatal("one user's flood evicted another user's approval")
	}
}

func TestApprovalManager_ConcurrentAccess(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cmd := fmt.Sprintf("reboot %d", idx)
			key := NewApprovalKey("user-1", "sess-1", "laptop", "/work", cmd)
			p, ch := mgr.Request(key, cmd, Match{RuleID: "power-control", Reason: "reboot"})
			if idx%2 == 0 {
				_, _ = mgr.Approve("user-1", p.ID)
				<-ch
				mgr.ConsumeApproved(key)
			} else {
				_, _ = mgr.Deny("user-1", p.ID)
				<-ch
			}
			_ = mgr.ListPending("user-1")
		}(i)
	}

	wg.Wait()
}

func TestApprovalManager_ActiveExpiryCallback(t *testing.T) {
	mgr := NewApprovalManager(40 * time.Millisecond)
	expiredCh := make(chan PendingApproval, 1)
	mgr.SetOnExpired(func(p PendingApproval) {
		expiredCh <- p
	})

	key := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "reboot")
	p, ch := mgr.Request(key, "reboot", Match{RuleID: "power-control", Reason: "reboot"})

	select {
	case exp := <-expiredCh:
		if exp.ID != p.ID || exp.Status != StatusExpired {
			t.Fatalf("unexpected expired payload: %+v", exp)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for active OnExpired callback")
	}

	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected waiter channel to close on expiry")
		}
	case <-time.After(time.Second):
		t.Fatal("waiter channel did not close on expiry")
	}
}

func TestApprovalManager_CancelWaiterAndDetached(t *testing.T) {
	mgr := NewApprovalManager(time.Minute)
	key1 := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "rm -rf /")
	key2 := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "reboot")

	// Shared pending approval with two waiters: canceling one keeps it pending until the second leaves.
	p1, ch1 := mgr.Request(key1, "rm -rf /", Match{RuleID: "rm-root", Reason: "danger"})
	_, ch2 := mgr.Request(key1, "rm -rf /", Match{RuleID: "rm-root", Reason: "danger"})

	if _, canceled := mgr.CancelWaiter(p1.ID, ch1); canceled {
		t.Fatal("expected CancelWaiter not to cancel while another waiter remains")
	}
	if got, canceled := mgr.CancelWaiter(p1.ID, ch2); !canceled || got == nil || got.Status != StatusCanceled {
		t.Fatalf("expected CancelWaiter to cancel when last waiter leaves, got %+v (%v)", got, canceled)
	}
	if list := mgr.ListPending("user-1"); len(list) != 0 {
		t.Fatalf("ListPending = %d, want 0", len(list))
	}

	// Detached entry is superseded by CancelDetachedForSession while awaited entry is kept.
	pDetached, chDet := mgr.Request(key1, "rm -rf /", Match{RuleID: "rm-root", Reason: "danger"})
	mgr.Unwait(pDetached.ID, chDet)
	pActive, _ := mgr.Request(key2, "reboot", Match{RuleID: "power-control", Reason: "reboot"})

	otherKey := NewApprovalKey("user-1", "sess-1", "laptop", "/work", "echo ok")
	canceled := mgr.CancelDetachedForSession("user-1", "sess-1", otherKey)
	if len(canceled) != 1 || canceled[0].ID != pDetached.ID {
		t.Fatalf("CancelDetachedForSession = %+v, want only %s", canceled, pDetached.ID)
	}
	remaining := mgr.ListPending("user-1")
	if len(remaining) != 1 || remaining[0].ID != pActive.ID {
		t.Fatalf("remaining pending = %+v, want only active %s", remaining, pActive.ID)
	}

	// CancelSession cancels everything in the session.
	sessCanceled := mgr.CancelSession("user-1", "sess-1")
	if len(sessCanceled) != 1 || sessCanceled[0].ID != pActive.ID {
		t.Fatalf("CancelSession = %+v, want %s", sessCanceled, pActive.ID)
	}
}
