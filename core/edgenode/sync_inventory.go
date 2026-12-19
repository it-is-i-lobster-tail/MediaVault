package edgenode

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

const (
	// inventoryEvery is how often the edge pulls its inventory; a policy
	// it applies asks for a pull at once.
	inventoryEvery = time.Minute
	// confirmEvery is the wait before the pull that confirms a withdrawal:
	// a copy goes only when two complete pulls agree it is gone, since a
	// paged pull is not one snapshot of the list.
	confirmEvery  = 5 * time.Second
	inventoryPage = edgegen.Limit(1000)
	// fetchers is how many objects are fetched at once.
	fetchers = 2
	// fetchIdle drops a fetch whose body made no progress for this long.
	fetchIdle = time.Minute
	// maxInventory bounds the list held in memory.
	maxInventory = 1 << 20
)

// invKey is an inventory entry's place: a blob of a service in a tier.
type invKey struct {
	tier string
	r    ref
}

type invEntry struct {
	size      int64
	digest    []byte
	placement string
}

// inventory is what the inventory sync knows; node.imu guards it.
type inventory struct {
	// last is the last complete pull, nil until there is one; tag its
	// ETag.
	last map[invKey]invEntry
	tag  string
	// pending is a held copy that the last pull did not list but the one
	// before did (or there was none before): the next pull is a full one,
	// without If-None-Match, to confirm it.
	pending bool
	// failed are the listed objects whose last fetch failed.
	failed map[invKey]bool
}

var (
	// errWithdrawn is an object the core no longer serves to this edge:
	// it left the inventory after the pull.
	errWithdrawn = errors.New("edgenode: the object left the inventory")
	// errNotListed is an object answered with another size or digest than
	// its inventory entry's; nothing of it is kept.
	errNotListed = errors.New("edgenode: the core answered an object that is not the listed one")
)

// pullSoon asks for an inventory pull now; one asked already covers it.
func (n *node) pullSoon() {
	select {
	case n.inventoryNow <- struct{}{}:
	default:
	}
}

// syncInventory pulls the inventory at once and then every
// inventoryEvery (confirmEvery while a withdrawal waits for its second
// pull), fetching what is missing and removing what is withdrawn, until
// ctx ends or the core refuses the credential. Failures back off,
// doubling to 5 minutes; what is held keeps being held meanwhile.
func (n *node) syncInventory(ctx context.Context) {
	backoff, wait := time.Duration(0), time.Duration(0)
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-n.inventoryNow:
			t.Stop()
		}
		pending, err := n.pullInventory(ctx)
		switch {
		case errors.Is(err, errRevoked):
			n.refused()
			return
		case ctx.Err() != nil:
			return
		case err != nil:
			backoff = min(max(2*backoff, firstBackoff), maxBackoff)
			n.log.Warn("inventory sync failed; retrying", "err", err, "retry_in", backoff.String())
			wait = backoff
		case pending:
			backoff, wait = 0, confirmEvery
		default:
			backoff, wait = 0, inventoryEvery
		}
	}
}

// pullInventory pulls the list once, removes what two complete pulls
// agree is gone and fetches what is listed and not held. pending reports
// a withdrawal waiting for its confirming pull.
func (n *node) pullInventory(ctx context.Context) (pending bool, err error) {
	n.imu.Lock()
	prev, tag := n.inv.last, n.inv.tag
	if n.inv.pending || prev == nil {
		tag = ""
	}
	n.imu.Unlock()
	cur, newTag, err := n.readInventory(ctx, tag)
	if err != nil {
		if !errors.Is(err, errRevoked) && ctx.Err() == nil {
			n.fail(codeInventoryUnavailable)
		}
		return false, err
	}
	if cur == nil { // not modified
		cur = prev
	} else {
		pending = n.withdraw(ctx, cur, prev)
		n.imu.Lock()
		n.inv.last, n.inv.tag, n.inv.pending = cur, newTag, pending
		for k := range n.inv.failed {
			if _, ok := cur[k]; !ok {
				delete(n.inv.failed, k)
			}
		}
		n.imu.Unlock()
	}
	return pending, n.fetchMissing(ctx, cur)
}

// readInventory reads every page of the list; with tag naming the
// current list it returns nil.
func (n *node) readInventory(ctx context.Context, tag string) (map[invKey]invEntry, string, error) {
	limit := inventoryPage
	params := &edgegen.ListEdgeInventoryParams{Limit: &limit}
	if tag != "" {
		params.IfNoneMatch = &tag
	}
	cur := map[invKey]invEntry{}
	first := ""
	for {
		status, header, body, err := n.call(func(bearer edgegen.RequestEditorFn) (*http.Response, error) {
			return n.link.ListEdgeInventory(ctx, params, bearer)
		})
		switch {
		case err != nil:
			return nil, "", err
		case status == http.StatusNotModified && params.Cursor == nil:
			return nil, tag, nil
		case status == http.StatusUnauthorized:
			return nil, "", errRevoked
		case status != http.StatusOK:
			return nil, "", fmt.Errorf("edgenode: inventory: the core answered %d", status)
		}
		et := header.Get("ETag")
		if params.Cursor == nil {
			first = et
		} else if et != first {
			return nil, "", errors.New("edgenode: inventory: a page of another pull")
		}
		var page edgegen.InventoryPage
		if json.Unmarshal(body, &page) != nil {
			return nil, "", errors.New("edgenode: inventory: the answer is not what the link expects")
		}
		for _, it := range page.Items {
			k, e, ok := entryOf(it)
			if !ok {
				return nil, "", errors.New("edgenode: inventory: an entry is not what the link expects")
			}
			cur[k] = e
		}
		if len(cur) > maxInventory {
			return nil, "", fmt.Errorf("edgenode: inventory: more than %d entries", maxInventory)
		}
		if page.NextCursor == nil {
			return cur, first, nil
		}
		params = &edgegen.ListEdgeInventoryParams{Limit: &limit, Cursor: page.NextCursor}
	}
}

func entryOf(it edgegen.InventoryItem) (invKey, invEntry, bool) {
	r, err := newRef(edge.Service(it.Service), it.ObjectID)
	if err != nil || (it.Tier != edgegen.EdgeTierHot && it.Tier != edgegen.EdgeTierCold) || it.Size < 0 {
		return invKey{}, invEntry{}, false
	}
	d, err := hex.DecodeString(it.Digest)
	if err != nil || len(d) != 48 {
		return invKey{}, invEntry{}, false
	}
	e := invEntry{size: it.Size, digest: d}
	if it.PlacementID != nil {
		if !edge.ValidUUID(*it.PlacementID) {
			return invKey{}, invEntry{}, false
		}
		e.placement = *it.PlacementID
	}
	return invKey{string(it.Tier), r}, e, true
}

// withdraw pins the hot entries of both pulls (so neither the cache's
// limits nor a policy evicts a placed copy before its withdrawal is
// confirmed) and removes every held copy neither pull lists. Before the
// first complete pull since start nothing is removed. pending reports a
// copy only cur leaves out, or a removal that failed.
func (n *node) withdraw(ctx context.Context, cur, prev map[invKey]invEntry) (pending bool) {
	var pins []string
	for _, m := range []map[invKey]invEntry{cur, prev} {
		for k := range m {
			if k.tier == edge.TierHot {
				pins = append(pins, k.r.id)
			}
		}
	}
	if err := n.tiers.hot.SetPins(ctx, pins); err != nil {
		n.log.Warn("the hot cache could not evict all it should", "err", err)
		n.fail(codeHotEvictFailed)
	}
	gone := func(k invKey) bool {
		if _, ok := cur[k]; ok {
			return false
		}
		if _, ok := prev[k]; prev == nil || ok {
			pending = true
			return false
		}
		return true
	}
	var removed, failed int
	for _, r := range n.tiers.hot.held() {
		if gone(invKey{edge.TierHot, r}) {
			if err := n.tiers.hot.Remove(ctx, r.svc, r.id); err != nil {
				failed++
			} else {
				removed++
			}
		}
	}
	for _, r := range n.tiers.cold.held() {
		if gone(invKey{edge.TierCold, r}) {
			if err := n.tiers.cold.Delete(ctx, r.svc, r.id); err != nil {
				failed++
			} else {
				removed++
			}
		}
	}
	if removed > 0 {
		n.log.Info("withdrawn objects removed", "count", removed)
		n.reportSoon()
	}
	if failed > 0 {
		n.log.Warn("withdrawn objects could not be removed; retrying", "count", failed)
		n.fail(codeRemoveFailed)
		pending = true
	}
	return pending
}

// fetchMissing fetches, fetchers at a time, every entry of cur its tier
// does not hold and has room for. Only a refused credential (or ctx
// ending) stops it; other failures are counted against their objects.
func (n *node) fetchMissing(ctx context.Context, cur map[invKey]invEntry) error {
	type job struct {
		k invKey
		e invEntry
	}
	var jobs []job
	var noRoom []invKey
	for k, e := range cur {
		switch {
		case n.holds(k):
		case !n.room(k, e.size):
			noRoom = append(noRoom, k)
		default:
			jobs = append(jobs, job{k, e})
		}
	}
	slices.SortFunc(jobs, func(a, b job) int { return cmp.Compare(a.k.r.id, b.k.r.id) })

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	results := map[invKey]error{}
	ch := make(chan job)
	var wg sync.WaitGroup
	for range fetchers {
		wg.Go(func() {
			for j := range ch {
				err := n.fetch(ctx, j.k, j.e)
				if errors.Is(err, errRevoked) {
					cancel()
				}
				mu.Lock()
				results[j.k] = err
				mu.Unlock()
			}
		})
	}
send:
	for _, j := range jobs {
		select {
		case ch <- j:
		case <-ctx.Done():
			break send
		}
	}
	close(ch)
	wg.Wait()

	var revoked bool
	codes := map[errorCode]int{}
	n.imu.Lock()
	if n.inv.failed == nil {
		n.inv.failed = map[invKey]bool{}
	}
	for _, k := range noRoom {
		n.inv.failed[k] = true
		codes[codeObjectNoRoom]++
	}
	for k, err := range results {
		switch {
		case err == nil:
			delete(n.inv.failed, k)
		case errors.Is(err, errRevoked):
			revoked = true
		case ctx.Err() != nil:
		default:
			n.inv.failed[k] = true
			codes[fetchCode(err)]++
		}
	}
	n.imu.Unlock()
	if revoked {
		return errRevoked
	}
	fetched := 0
	for _, err := range results {
		if err == nil {
			fetched++
		}
	}
	if fetched > 0 {
		n.log.Info("inventory objects fetched", "count", fetched)
		n.reportSoon()
	}
	for _, code := range slices.SortedFunc(maps.Keys(codes), func(a, b errorCode) int { return cmp.Compare(a.s, b.s) }) {
		n.log.Warn("inventory objects not held", "reason", code.s, "count", codes[code])
		n.fail(code)
	}
	return nil
}

func fetchCode(err error) errorCode {
	switch {
	case errors.Is(err, ErrNoRoom):
		return codeObjectNoRoom
	case errors.Is(err, errNotListed), errors.Is(err, objectstore.ErrDigestMismatch):
		return codeObjectNotVerified
	case errors.Is(err, errWithdrawn):
		return codeObjectWithdrawn
	}
	return codeObjectFetchFailed
}

func (n *node) holds(k invKey) bool {
	if k.tier == edge.TierHot {
		return n.tiers.hot.has(k.r)
	}
	return n.tiers.cold.has(k.r)
}

func (n *node) room(k invKey, size int64) bool {
	if k.tier == edge.TierHot {
		return n.tiers.hot.fits(k.r, size)
	}
	return n.tiers.cold.fits(size)
}

// fetch reads one object from the core into its tier, which keeps
// nothing unless the bytes have the entry's size and SHA-384.
func (n *node) fetch(ctx context.Context, k invKey, e invEntry) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The credential is held only until the core has answered the
	// headers: a rotation need not wait for a body.
	n.mu.RLock()
	resp, err := n.objects.GetInventoryObject(ctx, k.r.id, nil, n.bearerOf(n.st.credential))
	n.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("edgenode: object: %w", urlless(err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return errRevoked
	case http.StatusNotFound:
		return errWithdrawn
	default:
		return fmt.Errorf("edgenode: object: the core answered %d", resp.StatusCode)
	}
	size, err := strconv.ParseInt(resp.Header.Get("X-MediaVault-Object-Size"), 10, 64)
	if err != nil || size != e.size || resp.Header.Get("X-MediaVault-Object-Digest") != hex.EncodeToString(e.digest) {
		return errNotListed
	}
	body := &idleReader{r: resp.Body, t: time.AfterFunc(fetchIdle, cancel)}
	defer body.t.Stop()
	if k.tier == edge.TierHot {
		err = n.tiers.hot.Fill(ctx, k.r.svc, k.r.id, body, e.size, e.digest)
	} else {
		err = n.tiers.cold.Put(ctx, k.r.svc, k.r.id, body, e.size, e.digest)
	}
	if err != nil {
		return fmt.Errorf("edgenode: object: %w", urlless(err))
	}
	return nil
}

// idleReader cancels its fetch (through t) when no read returns for
// fetchIdle.
type idleReader struct {
	r io.Reader
	t *time.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.t.Reset(fetchIdle)
	return n, err
}

// urlless drops the request URL from a transport error.
func urlless(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// placementCount is one placement's part of the inventory, as the report
// carries it.
type placementCount struct {
	desired, held, failed   int64
	desiredBytes, heldBytes int64
}

// placementReports counts the last pull by the placements of policy p,
// in the policy's order.
func (n *node) placementReports(p edge.Policy) []edgegen.EdgePlacementReport {
	counts := make(map[string]*placementCount, len(p.Placements))
	for _, pl := range p.Placements {
		counts[pl.ID] = &placementCount{}
	}
	hot, cold := map[ref]bool{}, map[ref]bool{}
	for _, r := range n.tiers.hot.held() {
		hot[r] = true
	}
	for _, r := range n.tiers.cold.held() {
		cold[r] = true
	}
	n.imu.Lock()
	for k, e := range n.inv.last {
		c := counts[e.placement]
		if c == nil {
			continue
		}
		c.desired++
		c.desiredBytes += e.size
		if k.tier == edge.TierHot && hot[k.r] || k.tier == edge.TierCold && cold[k.r] {
			c.held++
			c.heldBytes += e.size
		} else if n.inv.failed[k] {
			c.failed++
		}
	}
	n.imu.Unlock()
	out := make([]edgegen.EdgePlacementReport, 0, len(p.Placements))
	for _, pl := range p.Placements {
		c := counts[pl.ID]
		out = append(out, edgegen.EdgePlacementReport{ID: pl.ID, Desired: c.desired, Held: c.held, Failed: c.failed, DesiredBytes: c.desiredBytes, HeldBytes: c.heldBytes})
	}
	return out
}
