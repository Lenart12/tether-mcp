package safety

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultApprovalTTL is how long a pending or approved command stays valid.
	DefaultApprovalTTL = 5 * time.Minute

	maxTrackedApprovals = 100 // per user
)

var (
	ErrApprovalNotFound = errors.New("approval not found")
	ErrForbidden        = errors.New("approval belongs to another user")
	ErrNotPending       = errors.New("approval is no longer pending")
)

// Match describes a catastrophic command rule hit.
type Match struct {
	RuleID string `json:"rule_id"`
	Reason string `json:"reason"`
}

type rule struct {
	id       string
	reason   string
	patterns []*regexp.Regexp
}

// cmdStart anchors a command name at a command boundary, skipping common wrappers
// (sudo, env, command, time, nohup, exec, nice) and an absolute path or backslash prefix.
// ponytail: regex tripwire for accidents, not a sandbox; a shell parser would be needed to stop deliberate evasion.
const cmdStart = `(?:^|[;&|(\n{'"` + "`" + `]|\$\(|\b(?:then|do|else)\s)\s*` +
	`(?:(?:sudo(?:\s+-\S+(?:\s+[a-z][\w-]*)?)*|command|env(?:\s+[A-Za-z_]\w*=\S*)*|time|nohup|exec|nice(?:\s+-n\s*-?\d+)?)\s+)*` +
	`(?:\\|/[\w./-]*/)?`

var rules = []rule{
	{
		id:     "rm-root",
		reason: "Recursive force-deletion of root, home directory, or drive root",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(
				cmdStart + `rm\s+` +
					`(?:-[a-zA-Z]*[rR][a-zA-Z]*f[a-zA-Z]*|-[a-zA-Z]*f[a-zA-Z]*[rR][a-zA-Z]*|` +
					`(?:-r|-R|--recursive)\s+(?:-[^\s;&|]+\s+)*(?:-f|--force)|` +
					`(?:-f|--force)\s+(?:-[^\s;&|]+\s+)*(?:-r|-R|--recursive))` +
					`(?:\s+[^;&|\n]*?)?\s+` +
					`["']?(?:/+\*?|~(?:/+\*?)?|\$\{?HOME\}?(?:/+\*?)?|[A-Za-z]:[\\/]+\*?)["']?(?:\s|[;&|)` + "`" + `]|$)`,
			),
			regexp.MustCompile(cmdStart + `find\s+["']?(?:/+|~/*|\$\{?HOME\}?/*)["']?\s[^;&|\n]*-delete\b`),
		},
	},
	{
		id:     "win-del-root",
		reason: "Recursive Windows or PowerShell deletion of a drive root",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(
				`(?i)(?:^|[;&|(\n])\s*(?:rd|rmdir|del|erase)\s+` +
					`(?:(?:[^;&|\n]*\s)?/s\b[^;&|\n]*\s["']?[a-z]:[\\/]+(?:\*(?:\.\*)?)?["']?(?:\s|[;&|)]|$)|` +
					`(?:[^;&|\n]*\s)?["']?[a-z]:[\\/]+(?:\*(?:\.\*)?)?["']?\s+[^;&|\n]*/s\b)`,
			),
			regexp.MustCompile(
				`(?i)(?:^|[;&|(\n])\s*(?:remove-item|ri|rm)\s+` +
					`(?:(?:[^;&|\n]*\s)?-r(?:ecurse)?\b[^;&|\n]*\s["']?(?:[a-z]:[\\/]+(?:\*(?:\.\*)?)?|/+\*?)["']?(?:\s|[;&|)]|$)|` +
					`(?:[^;&|\n]*\s)?["']?(?:[a-z]:[\\/]+(?:\*(?:\.\*)?)?|/+\*?)["']?\s+[^;&|\n]*-r(?:ecurse)?\b)`,
			),
		},
	},
	{
		id:     "disk-format",
		reason: "Disk formatting or partitioning command",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)` + cmdStart + `mkfs(?:\.[a-z0-9]+)?(?:\s|$|[;&|)])`),
			regexp.MustCompile(`(?i)(?:^|[;&|(\n])\s*format\s+[a-z]:(?:\s|$|[;&|)/])`),
			regexp.MustCompile(`(?i)(?:^|[;&|(\n])\s*diskpart(?:\s|$|[;&|)])`),
		},
	},
	{
		id:     "raw-dd",
		reason: "Raw block device write via dd",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(cmdStart + `dd\s+[^;&|\n]*\bof=/dev/(?:sd|nvme|hd|r?disk|x?vd|mmcblk)[a-z0-9]*`),
			regexp.MustCompile(`>\s*/dev/(?:sd|nvme|hd|r?disk|x?vd|mmcblk)[a-z0-9]*`),
		},
	},
	{
		id:     "power-control",
		reason: "System shutdown, reboot, poweroff, or halt command",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)` + cmdStart + `(?:systemctl\s+)?(?:shutdown|reboot|poweroff|halt|init\s+[06])(?:\s|$|[;&|)/])`),
		},
	},
	{
		id:     "pipe-to-shell",
		reason: "Downloading and piping remote content directly into a shell interpreter",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`(?i)` + cmdStart + `(?:curl|wget)\s+[^;&\n]*\|&?\s*(?:sudo(?:\s+-[a-zA-Z]+)*\s+)?(?:/[a-z0-9_./-]*)?(?:(?:ba|z|da|k|a)?sh|python[0-9.]*|perl|ruby|node)\b`),
			regexp.MustCompile(`(?i)(?:ba|z|da|k|a)?sh\s+<\(\s*(?:curl|wget)\s`),
			regexp.MustCompile(`(?i)(?:^|[;&|(\n])\s*(?:iwr|irm|invoke-webrequest|invoke-restmethod)\s+[^;&\n]*\|\s*(?:iex|invoke-expression)\b`),
		},
	},
	{
		id:     "fork-bomb",
		reason: "Shell fork bomb pattern",
		patterns: []*regexp.Regexp{
			regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`),
		},
	},
}

// CheckCommand tests a shell command against catastrophic command rules.
func CheckCommand(command string) (Match, bool) {
	for _, r := range rules {
		for _, p := range r.patterns {
			if p.MatchString(command) {
				return Match{RuleID: r.id, Reason: r.reason}, true
			}
		}
	}
	return Match{}, false
}

// ApprovalStatus represents the lifecycle state of an approval request.
type ApprovalStatus string

const (
	StatusPending  ApprovalStatus = "pending"
	StatusApproved ApprovalStatus = "approved"
	StatusDenied   ApprovalStatus = "denied"
	StatusExpired  ApprovalStatus = "expired"
	StatusCanceled ApprovalStatus = "canceled"
)

// ApprovalKey uniquely scopes an approval to a user, session, target, cwd, and command.
type ApprovalKey struct {
	UserID      string
	SessionID   string
	Target      string
	Cwd         string
	CommandHash string
}

// HashCommand returns the hex-encoded SHA-256 digest of command.
func HashCommand(command string) string {
	sum := sha256.Sum256([]byte(command))
	return hex.EncodeToString(sum[:])
}

// NewApprovalKey builds an ApprovalKey with the SHA-256 hash of command.
func NewApprovalKey(userID, sessionID, target, cwd, command string) ApprovalKey {
	return ApprovalKey{
		UserID:      userID,
		SessionID:   sessionID,
		Target:      target,
		Cwd:         cwd,
		CommandHash: HashCommand(command),
	}
}

// PendingApproval is the public view of a command approval request.
type PendingApproval struct {
	ID        string         `json:"id"`
	UserID    string         `json:"user_id"`
	SessionID string         `json:"session_id"`
	Target    string         `json:"target"`
	Cwd       string         `json:"cwd"`
	Command   string         `json:"command"`
	RuleID    string         `json:"rule_id"`
	Reason    string         `json:"reason"`
	Status    ApprovalStatus `json:"status"`
	CreatedAt time.Time      `json:"created_at"`
	ExpiresAt time.Time      `json:"expires_at"`
}

type approvalEntry struct {
	key      ApprovalKey
	approval PendingApproval
	waiters  []chan ApprovalStatus
	timer    *time.Timer
}

// ApprovalManager stores and coordinates server-side command approvals.
type ApprovalManager struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	byKey      map[ApprovalKey]*approvalEntry
	byID       map[string]*approvalEntry
	onExpired  func(PendingApproval)
}

// NewApprovalManager creates an ApprovalManager with the given TTL.
// If ttl <= 0, DefaultApprovalTTL is used.
func NewApprovalManager(ttl time.Duration) *ApprovalManager {
	if ttl <= 0 {
		ttl = DefaultApprovalTTL
	}
	return &ApprovalManager{
		ttl:        ttl,
		maxEntries: maxTrackedApprovals,
		byKey:      make(map[ApprovalKey]*approvalEntry),
		byID:       make(map[string]*approvalEntry),
	}
}

// SetOnExpired registers a callback invoked whenever a pending approval expires or is evicted.
func (m *ApprovalManager) SetOnExpired(fn func(PendingApproval)) {
	m.mu.Lock()
	m.onExpired = fn
	m.mu.Unlock()
}

// ConsumeApproved checks for a non-expired approved entry matching key, deletes it
// (single-use), and returns true if found.
func (m *ApprovalManager) ConsumeApproved(key ApprovalKey) bool {
	m.mu.Lock()
	expired := m.pruneLocked(time.Now())
	cb := m.onExpired

	entry, ok := m.byKey[key]
	if !ok || entry.approval.Status != StatusApproved {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return false
	}

	m.deleteEntryLocked(entry)
	m.mu.Unlock()
	notifyExpired(cb, expired)
	return true
}

// Request registers a pending approval for key (or reuses an existing pending one)
// and returns the approval metadata plus a channel that receives the final status.
func (m *ApprovalManager) Request(key ApprovalKey, command string, match Match) (*PendingApproval, <-chan ApprovalStatus) {
	m.mu.Lock()

	now := time.Now()
	expired := m.pruneLocked(now)
	cb := m.onExpired

	if existing, ok := m.byKey[key]; ok {
		switch existing.approval.Status {
		case StatusPending:
			ch := make(chan ApprovalStatus, 1)
			existing.waiters = append(existing.waiters, ch)
			cp := existing.approval
			m.mu.Unlock()
			notifyExpired(cb, expired)
			return &cp, ch
		case StatusApproved:
			ch := make(chan ApprovalStatus, 1)
			ch <- StatusApproved
			close(ch)
			cp := existing.approval
			m.mu.Unlock()
			notifyExpired(cb, expired)
			return &cp, ch
		default:
			m.deleteEntryLocked(existing)
		}
	}

	if evicted, ok := m.evictOverflowLocked(key.UserID); ok {
		expired = append(expired, evicted)
	}

	id := newApprovalID()
	ch := make(chan ApprovalStatus, 1)
	entry := &approvalEntry{
		key: key,
		approval: PendingApproval{
			ID:        id,
			UserID:    key.UserID,
			SessionID: key.SessionID,
			Target:    key.Target,
			Cwd:       key.Cwd,
			Command:   command,
			RuleID:    match.RuleID,
			Reason:    match.Reason,
			Status:    StatusPending,
			CreatedAt: now,
			ExpiresAt: now.Add(m.ttl),
		},
		waiters: []chan ApprovalStatus{ch},
	}
	entry.timer = time.AfterFunc(m.ttl, func() {
		m.expireEntry(entry)
	})

	m.byKey[key] = entry
	m.byID[id] = entry

	cp := entry.approval
	m.mu.Unlock()
	notifyExpired(cb, expired)
	return &cp, ch
}

// Unwait detaches a waiting channel from a pending approval (e.g., when an in-call wait times out)
// while leaving the approval pending for retry.
func (m *ApprovalManager) Unwait(id string, ch <-chan ApprovalStatus) {
	m.mu.Lock()
	if entry, ok := m.byID[id]; ok {
		removeWaiterLocked(entry, ch)
	}
	m.mu.Unlock()
}

// CancelWaiter detaches ch from a pending approval; if no other waiters remain on it,
// the pending approval is canceled and returned.
func (m *ApprovalManager) CancelWaiter(id string, ch <-chan ApprovalStatus) (*PendingApproval, bool) {
	m.mu.Lock()
	entry, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		return nil, false
	}
	removeWaiterLocked(entry, ch)
	if entry.approval.Status != StatusPending || len(entry.waiters) > 0 {
		m.mu.Unlock()
		return nil, false
	}
	entry.approval.Status = StatusCanceled
	cp := entry.approval
	m.deleteEntryLocked(entry)
	m.mu.Unlock()
	return &cp, true
}

// CancelDetachedForSession cancels any pending approvals for (userID, sessionID) that have
// no active in-call waiter and do not match exceptKey.
func (m *ApprovalManager) CancelDetachedForSession(userID, sessionID string, exceptKey ApprovalKey) []PendingApproval {
	m.mu.Lock()
	expired := m.pruneLocked(time.Now())
	cb := m.onExpired

	var canceled []PendingApproval
	for _, entry := range m.byID {
		if entry.approval.UserID != userID || entry.approval.SessionID != sessionID {
			continue
		}
		if entry.approval.Status != StatusPending || len(entry.waiters) > 0 || entry.key == exceptKey {
			continue
		}
		entry.approval.Status = StatusCanceled
		canceled = append(canceled, entry.approval)
		m.deleteEntryLocked(entry)
	}
	m.mu.Unlock()
	notifyExpired(cb, expired)
	return canceled
}

// CancelSession cancels all pending approvals for (userID, sessionID) and wakes any waiters.
func (m *ApprovalManager) CancelSession(userID, sessionID string) []PendingApproval {
	m.mu.Lock()
	expired := m.pruneLocked(time.Now())
	cb := m.onExpired

	var canceled []PendingApproval
	for _, entry := range m.byID {
		if entry.approval.UserID != userID || entry.approval.SessionID != sessionID {
			continue
		}
		if entry.approval.Status != StatusPending {
			continue
		}
		entry.approval.Status = StatusCanceled
		closeWaiters(entry)
		canceled = append(canceled, entry.approval)
		m.deleteEntryLocked(entry)
	}
	m.mu.Unlock()
	notifyExpired(cb, expired)
	return canceled
}

// Approve marks a pending approval owned by userID as approved and wakes waiters.
func (m *ApprovalManager) Approve(userID, id string) (*PendingApproval, error) {
	m.mu.Lock()

	now := time.Now()
	expired := m.pruneLocked(now)
	cb := m.onExpired

	entry, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return nil, ErrApprovalNotFound
	}
	if entry.approval.UserID != userID {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return nil, ErrForbidden
	}
	if entry.approval.Status != StatusPending {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return nil, ErrNotPending
	}

	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	entry.approval.Status = StatusApproved
	entry.approval.ExpiresAt = now.Add(m.ttl)
	notifyWaiters(entry, StatusApproved)

	cp := entry.approval
	m.mu.Unlock()
	notifyExpired(cb, expired)
	return &cp, nil
}

// Deny marks a pending approval owned by userID as denied, removes it, and wakes waiters.
func (m *ApprovalManager) Deny(userID, id string) (*PendingApproval, error) {
	m.mu.Lock()

	expired := m.pruneLocked(time.Now())
	cb := m.onExpired

	entry, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return nil, ErrApprovalNotFound
	}
	if entry.approval.UserID != userID {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return nil, ErrForbidden
	}
	if entry.approval.Status != StatusPending {
		m.mu.Unlock()
		notifyExpired(cb, expired)
		return nil, ErrNotPending
	}

	entry.approval.Status = StatusDenied
	notifyWaiters(entry, StatusDenied)
	m.deleteEntryLocked(entry)

	cp := entry.approval
	m.mu.Unlock()
	notifyExpired(cb, expired)
	return &cp, nil
}

// ListPending prunes expired entries and returns all pending approvals for userID.
func (m *ApprovalManager) ListPending(userID string) []PendingApproval {
	m.mu.Lock()

	expired := m.pruneLocked(time.Now())
	cb := m.onExpired

	out := make([]PendingApproval, 0)
	for _, entry := range m.byID {
		if entry.approval.UserID == userID && entry.approval.Status == StatusPending {
			out = append(out, entry.approval)
		}
	}
	m.mu.Unlock()
	notifyExpired(cb, expired)

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func (m *ApprovalManager) expireEntry(target *approvalEntry) {
	m.mu.Lock()
	cur, ok := m.byID[target.approval.ID]
	if !ok || cur != target || cur.approval.Status != StatusPending {
		m.mu.Unlock()
		return
	}
	cur.approval.Status = StatusExpired
	cp := cur.approval
	closeWaiters(cur)
	m.deleteEntryLocked(cur)
	cb := m.onExpired
	m.mu.Unlock()

	if cb != nil {
		cb(cp)
	}
}

func (m *ApprovalManager) pruneLocked(now time.Time) []PendingApproval {
	var expired []PendingApproval
	for _, entry := range m.byID {
		if !now.Before(entry.approval.ExpiresAt) {
			if entry.approval.Status == StatusPending {
				entry.approval.Status = StatusExpired
				expired = append(expired, entry.approval)
			}
			closeWaiters(entry)
			m.deleteEntryLocked(entry)
		}
	}
	return expired
}

// evictOverflowLocked drops userID's oldest entry once that user hits the cap,
// so one user can't evict another user's approvals.
func (m *ApprovalManager) evictOverflowLocked(userID string) (PendingApproval, bool) {
	var oldest *approvalEntry
	count := 0
	for _, entry := range m.byID {
		if entry.approval.UserID != userID {
			continue
		}
		count++
		if oldest == nil || entry.approval.CreatedAt.Before(oldest.approval.CreatedAt) {
			oldest = entry
		}
	}
	if count >= m.maxEntries {
		var evicted PendingApproval
		wasPending := oldest.approval.Status == StatusPending
		if wasPending {
			oldest.approval.Status = StatusExpired
			evicted = oldest.approval
		}
		closeWaiters(oldest)
		m.deleteEntryLocked(oldest)
		return evicted, wasPending
	}
	return PendingApproval{}, false
}

func (m *ApprovalManager) deleteEntryLocked(entry *approvalEntry) {
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	delete(m.byKey, entry.key)
	delete(m.byID, entry.approval.ID)
}

func removeWaiterLocked(entry *approvalEntry, target <-chan ApprovalStatus) {
	for i, ch := range entry.waiters {
		if ch == target {
			entry.waiters = append(entry.waiters[:i], entry.waiters[i+1:]...)
			return
		}
	}
}

func notifyExpired(cb func(PendingApproval), list []PendingApproval) {
	if cb == nil {
		return
	}
	for _, item := range list {
		cb(item)
	}
}

func notifyWaiters(entry *approvalEntry, status ApprovalStatus) {
	for _, ch := range entry.waiters {
		ch <- status
		close(ch)
	}
	entry.waiters = nil
}

func closeWaiters(entry *approvalEntry) {
	for _, ch := range entry.waiters {
		close(ch)
	}
	entry.waiters = nil
}

func newApprovalID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic("safety: crypto/rand read failed: " + err.Error())
	}
	return hex.EncodeToString(buf[:])
}
