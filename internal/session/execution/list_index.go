package execution

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/btree"
)

type listScope struct {
	host, class, principal, context string
	all                             bool
}

type listPosition struct {
	accepted                time.Time
	session, instance, hash string
}

func (p listPosition) less(q listPosition) bool {
	if order := p.accepted.Compare(q.accepted); order != 0 {
		return order > 0
	}
	if order := cmp.Compare(p.session, q.session); order != 0 {
		return order < 0
	}
	if order := cmp.Compare(p.instance, q.instance); order != 0 {
		return order < 0
	}
	return p.hash < q.hash
}

func positionOf(r Receipt) listPosition {
	ref := r.Binding.Reservation
	return listPosition{r.AcceptedAt.UTC(), ref.ID, ref.Instance, r.Binding.RequestHash}
}

// Entry identity is its revision. Every visible replacement gets a new entry,
// including a replacement whose list metadata happens to be identical.
type listEntry struct {
	listPosition
	scope listScope
	ended bool
}

func entryFor(r Receipt) *listEntry {
	if r.Binding.Mode() == KindLine || r.Key.Class == InternalServiceClass {
		return nil
	}
	k := r.Key
	return &listEntry{positionOf(r), listScope{k.Host, k.Class, k.Principal, k.Context, false}, r.Phase == phaseTerminal}
}

type listTree struct {
	entries map[string]*listEntry
	trees   map[listScope]*btree.BTreeG[*listEntry]
}

func newListTree() *listTree {
	return &listTree{make(map[string]*listEntry), make(map[listScope]*btree.BTreeG[*listEntry])}
}

func (t *listTree) replace(hash string, next *listEntry) {
	prev := t.entries[hash]
	if prev != nil && (next == nil || *prev != *next) {
		t.visitScopes(prev, false)
		delete(t.entries, hash)
	}
	if next != nil {
		t.entries[hash] = next
		t.visitScopes(next, true)
	}
}

func (t *listTree) visitScopes(e *listEntry, insert bool) {
	scope := e.scope
	if !e.ended {
		t.update(scope, e, insert)
	}
	scope.all = true
	t.update(scope, e, insert)
	if scope.context == "" {
		return
	}
	scope.context = ""
	t.update(scope, e, insert)
	if !e.ended {
		scope.all = false
		t.update(scope, e, insert)
	}
}

func (t *listTree) update(scope listScope, e *listEntry, insert bool) {
	tree := t.trees[scope]
	if !insert {
		tree.Delete(e)
		if tree.Len() == 0 {
			delete(t.trees, scope)
		}
		return
	}
	if tree == nil {
		tree = btree.NewG(16, func(a, b *listEntry) bool { return a.less(b.listPosition) })
		t.trees[scope] = tree
	}
	tree.ReplaceOrInsert(e)
}

type listBuild struct {
	done   chan struct{}
	deltas map[string]*listEntry
}

type listIndex struct {
	mu       sync.Mutex
	tree     *listTree
	build    *listBuild
	changing map[string]chan struct{}

	beforeConfirm func(string) // test hook after decoding the open descriptor
	afterScan     func()       // test hook before reconciling changes with the scanned tree
}

func (ix *listIndex) begin(hash string) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.tree == nil && ix.build == nil {
		return
	}
	if ix.changing == nil {
		ix.changing = make(map[string]chan struct{})
	}
	ix.changing[hash] = nil
}

func (ix *listIndex) finish(hash string, replace bool, receipt *Receipt) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if done := ix.changing[hash]; done != nil {
		defer close(done)
	}
	delete(ix.changing, hash)
	if !replace || (ix.tree == nil && ix.build == nil) {
		return
	}
	var entry *listEntry
	if receipt != nil {
		entry = entryFor(*receipt)
	}
	if ix.tree != nil {
		ix.tree.replace(hash, entry)
	}
	if ix.build != nil {
		ix.build.deltas[hash] = entry
	}
}

func (ix *listIndex) invalidate() {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.tree = nil
	if ix.build != nil {
		close(ix.build.done)
		ix.build = nil
	}
}

// PrepareList rebuilds the in-memory listing index when needed.
func (j *Journal) PrepareList(ctx context.Context) error {
	for ctx.Err() == nil {
		err := j.prepareList(ctx)
		if !errors.Is(err, errListChanged) {
			return err
		}
	}
	return executionBoundaryError("prepare receipt index", ctx.Err())
}

func (j *Journal) prepareList(ctx context.Context) error {
	ix := &j.list
	ix.mu.Lock()
	if ix.tree != nil {
		ix.mu.Unlock()
		return nil
	}
	if ix.build == nil {
		build := &listBuild{make(chan struct{}), make(map[string]*listEntry)}
		ix.build = build
		ix.mu.Unlock()
		return j.buildListIndex(ctx, build)
	}
	done := ix.build.done
	ix.mu.Unlock()
	select {
	case <-done:
		return errListChanged
	case <-ctx.Done():
		return executionBoundaryError("wait for receipt index", ctx.Err())
	}
}

func (j *Journal) buildListIndex(ctx context.Context, build *listBuild) error {
	tree, err := j.scanListTree(ctx)
	ix := &j.list
	if hook := ix.afterScan; hook != nil && err == nil {
		hook()
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.build != build {
		return errListChanged
	}
	defer close(build.done)
	ix.build = nil
	if err != nil {
		return err
	}
	for hash, next := range build.deltas {
		tree.replace(hash, next)
	}
	ix.tree = tree
	return nil
}

func (j *Journal) scanListTree(ctx context.Context) (*listTree, error) {
	gate, err := j.lock(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := j.files.Names("execution/requests")
	if err = errors.Join(err, gate.Close()); err != nil {
		return nil, err
	}
	tree := newListTree()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, executionBoundaryError("scan receipt index", err)
		}
		name := entry.Name()
		if len(name) != 64+len(requestJSONSuffix) || !strings.HasSuffix(name, requestJSONSuffix) {
			continue
		}
		hash := strings.TrimSuffix(name, requestJSONSuffix)
		var r Receipt
		if err := j.files.Read(requestName(hash), &r); err == nil && validateRecord(hash, r) == nil {
			tree.replace(hash, entryFor(r))
		}
	}
	return tree, nil
}

func (ix *listIndex) candidates(scope listScope, after *listPosition, limit int) (*listTree, []*listEntry) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	tree := ix.tree
	if tree == nil || tree.trees[scope] == nil {
		return tree, nil
	}
	batch := make([]*listEntry, 0, limit)
	add := func(e *listEntry) bool {
		if after != nil && !after.less(e.listPosition) {
			return true
		}
		batch = append(batch, e)
		return len(batch) < limit
	}
	if after == nil {
		tree.trees[scope].Ascend(add)
		return tree, batch
	}
	tree.trees[scope].AscendGreaterOrEqual(&listEntry{listPosition: *after}, add)
	return tree, batch
}

func (ix *listIndex) current(tree *listTree, entry *listEntry) bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.isCurrent(tree, entry)
}

func (ix *listIndex) isCurrent(tree *listTree, entry *listEntry) bool {
	_, pending := ix.changing[entry.hash]
	return !pending && ix.tree == tree && tree.entries[entry.hash] == entry
}

var errListChanged = errors.New("execution list changed during receipt observation")

func (j *Journal) purgeListReceipt(hash string) error {
	name := requestName(hash)
	j.list.begin(hash)
	err := j.files.Remove(name, "execution/.barrier")
	_, statErr := j.files.root.Lstat(name)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		j.list.finish(hash, true, nil)
	case statErr == nil:
		j.list.finish(hash, false, nil)
	default:
		j.list.invalidate()
		j.list.finish(hash, false, nil)
	}
	return errors.Join(err, executionBoundaryError("inspect purged receipt", missingOK(statErr)))
}

func missingOK(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
