package execution

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	requestJSONSuffix       = ".json"
	defaultListLimit        = 100
	maxListLimit            = 500
	defaultListMaxWireBytes = 2 << 20
	maxListCursorBytes      = 2048
)

// ErrListCursorInvalid indicates a malformed or mismatched execution list cursor.
var ErrListCursorInvalid = errors.New("execution list cursor is invalid or bound to another owner or filter")

// ListQuery bounds one host-side page of caller-owned execution receipts.
type ListQuery struct {
	Host         string
	Class        string
	Principal    string
	Context      string
	IncludeEnded bool
	Limit        int
	Cursor       string
	MaxBytes     int
	Observe      func(context.Context, Receipt, ListObservation) (Receipt, error)
}

type ListPageResult struct {
	Receipts   []Receipt
	NextCursor *string
}

type listCursorPayload struct {
	Host       string    `json:"host"`
	Class      string    `json:"class"`
	Principal  string    `json:"principal"`
	Context    string    `json:"context,omitempty"`
	All        bool      `json:"all"`
	AcceptedAt time.Time `json:"acceptedAt"`
	SessionID  string    `json:"sessionId"`
	Instance   string    `json:"instance,omitempty"`
	Hash       string    `json:"hash,omitempty"`
}

// ListPage seeks in the caller's index before opening any receipt. The index
// only selects candidates; their protected files still authorize each result.
func (j *Journal) ListPage(ctx context.Context, query ListQuery, encodeSize func(Receipt) int) (ListPageResult, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		return ListPageResult{}, fmt.Errorf("execution list limit exceeds %d: %w", maxListLimit, ErrListCursorInvalid)
	}
	maxBytes := query.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultListMaxWireBytes
	}
	after, err := decodeListCursor(query)
	if err != nil {
		return ListPageResult{}, err
	}
	state := listPage{query: query, after: after, limit: limit, maxBytes: maxBytes, encodeSize: encodeSize}
	return j.collectPage(ctx, &state)
}

func decodeListCursor(query ListQuery) (*listPosition, error) {
	if query.Cursor == "" {
		return nil, nil
	}
	if len(query.Cursor) > maxListCursorBytes {
		return nil, ErrListCursorInvalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(query.Cursor)
	if err != nil {
		return nil, ErrListCursorInvalid
	}
	var c listCursorPayload
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, ErrListCursorInvalid
	}
	if c.Host != query.Host || c.Class != query.Class || c.Principal != query.Principal || c.Context != query.Context || c.All != query.IncludeEnded || c.SessionID == "" {
		return nil, ErrListCursorInvalid
	}
	if c.Instance == "" && c.Hash == "" {
		// Older cursors exclude every receipt at the same time and session ID.
		return &listPosition{c.AcceptedAt, c.SessionID, "~", ""}, nil
	}
	if !validDigest(c.Hash) || !validListInstance(c.Instance) {
		return nil, ErrListCursorInvalid
	}
	return &listPosition{c.AcceptedAt, c.SessionID, c.Instance, c.Hash}, nil
}

func validListInstance(instance string) bool {
	if len(instance) != 32 {
		return false
	}
	for _, ch := range instance {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func encodeListCursor(query ListQuery, last Receipt) string {
	p := positionOf(last)
	raw, _ := json.Marshal(listCursorPayload{
		Host: query.Host, Class: query.Class, Principal: query.Principal,
		Context: query.Context, All: query.IncludeEnded, AcceptedAt: p.accepted.UTC(),
		SessionID: p.session, Instance: p.instance, Hash: p.hash,
	})
	return base64.RawURLEncoding.EncodeToString(raw)
}

type listPage struct {
	query                      ListQuery
	after                      *listPosition
	limit, maxBytes, usedBytes int
	encodeSize                 func(Receipt) int
	result                     ListPageResult
}

func (j *Journal) collectPage(ctx context.Context, page *listPage) (ListPageResult, error) {
	q := page.query
	scope := listScope{q.Host, q.Class, q.Principal, q.Context, q.IncludeEnded}
	page.result.Receipts = make([]Receipt, 0, min(page.limit, 32))
	for {
		if err := j.PrepareList(ctx); err != nil {
			return ListPageResult{}, err
		}
		tree, batch := j.list.candidates(scope, page.after, min(32, page.limit-len(page.result.Receipts)+1))
		if tree == nil {
			continue
		}
		if len(batch) == 0 {
			return page.result, nil
		}
		done, err := j.collectCandidates(ctx, page, tree, batch)
		if err != nil || done {
			return page.result, err
		}
	}
}

func (j *Journal) collectCandidates(ctx context.Context, page *listPage, tree *listTree, batch []*listEntry) (bool, error) {
	for _, entry := range batch {
		receipt, err := j.listReceipt(ctx, page.query, tree, entry)
		if errors.Is(err, errListChanged) {
			return false, j.waitListChange(ctx, entry)
		}
		if ctx.Err() != nil {
			return false, executionBoundaryError("list execution receipts", ctx.Err())
		}
		page.after = &entry.listPosition
		if err == nil && (page.query.IncludeEnded || receipt.Phase != phaseTerminal) && page.append(receipt) {
			return true, nil
		}
	}
	return false, nil
}

func (p *listPage) append(r Receipt) bool {
	size := receiptSize(r, p.encodeSize)
	receipts := p.result.Receipts
	if len(receipts) >= p.limit || (len(receipts) > 0 && size > p.maxBytes-p.usedBytes) {
		next := encodeListCursor(p.query, receipts[len(receipts)-1])
		p.result.NextCursor = &next
		return true
	}
	p.result.Receipts = append(p.result.Receipts, r)
	p.usedBytes += size
	return false
}

func receiptSize(rec Receipt, encodeSize func(Receipt) int) int {
	if encodeSize != nil {
		return encodeSize(rec)
	}
	raw, _ := json.Marshal(rec)
	return len(raw) + 2
}

func (j *Journal) waitListChange(ctx context.Context, entry *listEntry) error {
	j.list.mu.Lock()
	done, changing := j.list.changing[entry.hash]
	if changing && done == nil {
		done = make(chan struct{})
		j.list.changing[entry.hash] = done
	}
	j.list.mu.Unlock()
	if !changing {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return executionBoundaryError("wait for receipt replacement", ctx.Err())
	}
}

func (j *Journal) listReceipt(ctx context.Context, q ListQuery, tree *listTree, entry *listEntry) (Receipt, error) {
	r, err := j.confirmListReceipt(tree, entry)
	if err != nil {
		if !j.list.current(tree, entry) {
			return Receipt{}, errListChanged
		}
		return Receipt{}, err
	}
	r = j.withLaunchCwd(r)
	publish := ListObservation{j, tree, entry, r}
	refreshed, err := publish.refresh(ctx)
	if errors.Is(err, errListChanged) {
		return Receipt{}, err
	}
	if err == nil {
		r = refreshed
	}
	if q.Observe == nil || r.Phase == phaseTerminal {
		return r, nil
	}
	observed, err := q.Observe(ctx, r, publish)
	if errors.Is(err, errListChanged) {
		return Receipt{}, err
	}
	if err == nil && observed.Binding == r.Binding && observed.Key == r.Key {
		r = observed
	}
	return r, nil
}

func (j *Journal) confirmListReceipt(tree *listTree, entry *listEntry) (r Receipt, err error) {
	name := requestName(entry.hash)
	file, err := j.files.open(name, os.O_RDONLY)
	if err != nil {
		return r, err
	}
	defer func() { err = errors.Join(err, j.files.closeFile(file)) }()
	info, err := file.Stat()
	if err != nil {
		return r, executionBoundaryError("inspect receipt descriptor", err)
	}
	stamp, ok := stampFromInfo(info)
	if !ok {
		return r, fmt.Errorf("execution: receipt has no file identity")
	}
	if err := decodeRecord(file, &r, MaxRecord); err != nil {
		return r, err
	}
	if err := validateRecord(entry.hash, r); err != nil {
		return r, err
	}
	if confirmed := entryFor(r); confirmed == nil || *confirmed != *entry {
		return r, fmt.Errorf("execution: receipt differs from indexed owner or position")
	}
	if hook := j.list.beforeConfirm; hook != nil {
		hook(entry.hash)
	}
	return r, j.confirmListDescriptor(tree, entry, name, file, stamp)
}

func (j *Journal) confirmListDescriptor(tree *listTree, entry *listEntry, name string, file *os.File, stamp fileStamp) error {
	f := j.files
	cache := f.fault == nil || f.faultKeepsMemory
	if !cache || !f.wasConfirmed(name, stamp) {
		if err := f.dataSync(file); err != nil {
			return err
		}
	}
	if err := f.syncNamespace(name, file); err != nil {
		return err
	}
	info, err := f.root.Lstat(name)
	if err != nil {
		return executionBoundaryError("inspect indexed receipt path", err)
	}
	if err := unlinkedRecord(info); err != nil {
		return err
	}
	if current, ok := stampFromInfo(info); !ok || current != stamp {
		return fmt.Errorf("execution: receipt path changed during confirmation")
	}
	j.list.mu.Lock()
	defer j.list.mu.Unlock()
	if !j.list.isCurrent(tree, entry) {
		return errListChanged
	}
	if cache {
		f.remember(name, stamp)
	}
	return nil
}

// ListObservation lets the daemon record observations against the
// confirmed receipt version even if the worker changed while it was probed.
type ListObservation struct {
	journal *Journal
	tree    *listTree
	entry   *listEntry
	r       Receipt
}

func (p ListObservation) Published(ctx context.Context) (Receipt, error) {
	return p.journal.published(ctx, p.r.Binding, p.current)
}

// Settle returns a terminal receipt if a final result was proved. An empty
// receipt leaves the worker's outcome uncertain. A changed revision retries
// the enclosing list observation.
func (p ListObservation) Settle(ctx context.Context) (Receipt, error) {
	result, err := p.journal.result(ctx, p.r.Binding)
	if err != nil {
		return p.unchanged(Receipt{})
	}
	settled, err := p.apply(ctx, result, nil)
	if errors.Is(err, errListChanged) {
		return settled, err
	}
	if err != nil {
		return p.unchanged(Receipt{})
	}
	return settled, nil
}

func (p ListObservation) current() bool {
	return p.entry != nil && p.journal.list.current(p.tree, p.entry)
}

func (p ListObservation) unchanged(r Receipt) (Receipt, error) {
	if !p.current() {
		return Receipt{}, errListChanged
	}
	return r, nil
}

func (p *ListObservation) refresh(ctx context.Context) (Receipt, error) {
	j, r := p.journal, p.r
	result, evidenceErr := j.refreshEvidence(ctx, r)
	if evidenceErr != nil && !IsResultPending(evidenceErr) {
		return r, evidenceErr
	}
	if r.Phase == phaseTerminal {
		if now := j.clock(); !needsTerminalAnchor(r, now) {
			return p.unchanged(j.terminalRetentionView(r, now))
		}
	}
	if IsResultPending(evidenceErr) && j.pendingListReceiptUnchanged(r) {
		return p.unchanged(r)
	}
	return p.apply(ctx, result, evidenceErr)
}

func (p *ListObservation) apply(ctx context.Context, result Result, evidenceErr error) (Receipt, error) {
	j := p.journal
	gate, err := j.lock(ctx)
	if err != nil {
		return p.r, err
	}
	defer func() { _ = gate.Close() }()
	if !p.current() {
		return Receipt{}, errListChanged
	}
	r, err := j.applyRefresh(p.r, result, evidenceErr)
	j.list.mu.Lock()
	defer j.list.mu.Unlock()
	if j.list.tree != p.tree {
		return Receipt{}, errListChanged
	}
	revision := p.tree.entries[p.entry.hash]
	if err != nil && p.entry != revision {
		return Receipt{}, errListChanged
	}
	if err == nil {
		p.entry, p.r = revision, r
	}
	return r, err
}

func (j *Journal) pendingListReceiptUnchanged(r Receipt) bool {
	if r.Phase == phaseTerminal || r.Binding.Reservation.BootID != j.boot {
		return false
	}
	if r.Phase != phaseReserved {
		return true
	}
	if r.Owner != j.owner {
		return false
	}
	var d dispatch
	return errors.Is(j.files.Read(attempt(r.Binding, "dispatch.json"), &d), os.ErrNotExist)
}
