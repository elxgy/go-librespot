package tracks

import (
	"context"
	"fmt"
	"slices"
	"time"

	librespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"
	"math/rand/v2"
)

type List struct {
	log librespot.Logger

	ctx *spclient.ContextResolver

	shuffled bool
	tracks   *pagedList[*connectpb.ContextTrack]

	// playbackOrder maps playback positions to context indices in the pagedList.
	// The pagedList is NEVER mutated by shuffle — it always holds tracks in
	// original context order. Only playbackOrder changes.
	playbackOrder      []int // playback position → context index
	playbackPos        int   // current position in playback order (-1 = not started)
	detachedIncomplete bool

	playingQueue       bool
	queue              []*connectpb.ContextTrack
	maxTracksInContext int
	dropped            map[int]struct{}
}

func NewTrackListFromContext(ctx context.Context, log_ librespot.Logger, sp *spclient.Spclient, spotCtx *connectpb.Context, maxTracksInContext int) (_ *List, err error) {
	tl := &List{}
	tl.ctx, err = spclient.NewContextResolver(ctx, log_, sp, spotCtx)
	if err != nil {
		return nil, fmt.Errorf("failed initializing context resolver: %w", err)
	}

	tl.log = log_.WithField("uri", tl.ctx.Uri())
	tl.log.Debugf("resolved context of %s", tl.ctx.Type())

	tl.tracks = newPagedList[*connectpb.ContextTrack](tl.log, tl.ctx)
	tl.playbackPos = -1
	if maxTracksInContext <= 0 {
		maxTracksInContext = MaxTracksInContext
	}
	tl.maxTracksInContext = maxTracksInContext
	return tl, nil
}

type PageFetch struct {
	owner   *List
	epoch   uint64
	request spclient.PageFetch
}

type PageResult struct {
	fetch  PageFetch
	result spclient.PageResult
}

// NextPageFetch snapshots an input for background fetch without extending the list.
func (tl *List) NextPageFetch() (PageFetch, error) {
	idx := 0
	if n := len(tl.tracks.list); n > 0 {
		idx = tl.tracks.list[n-1].pageIdx + 1
	}
	req, err := tl.ctx.NextPageFetch(idx)
	if err != nil {
		return PageFetch{}, err
	}
	return PageFetch{owner: tl, epoch: tl.tracks.epoch, request: req}, nil
}

func (f PageFetch) Index() int  { return f.request.Index() }
func (f PageFetch) URL() string { return f.request.URL() }

// FetchPage performs I/O without mutating the owning list or resolver.
func (f PageFetch) FetchPage(ctx context.Context) (PageResult, error) {
	result, err := f.owner.ctx.FetchPage(ctx, f.request)
	if err != nil {
		return PageResult{}, err
	}
	return PageResult{fetch: f, result: result}, nil
}

// ApplyPage must run on the list owner; stale and duplicate results are rejected.
func (tl *List) ApplyPage(result PageResult) error {
	if result.fetch.owner != tl || result.fetch.epoch != tl.tracks.epoch {
		return fmt.Errorf("stale context page result")
	}
	idx := 0
	if n := len(tl.tracks.list); n > 0 {
		idx = tl.tracks.list[n-1].pageIdx + 1
	}
	if idx != result.fetch.request.Index() || !tl.ctx.MatchesPageFetch(result.fetch.request) {
		return fmt.Errorf("stale context page result")
	}
	items, err := tl.ctx.ApplyPage(result.result)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return fmt.Errorf("loaded an empty page for %d", idx)
	}
	for i, item := range items {
		tl.tracks.list = append(tl.tracks.list, pagedListItem[*connectpb.ContextTrack]{item: item, pageIdx: idx, itemIdx: i})
	}
	tl.extendPlaybackOrder()
	tl.detachedIncomplete = true
	return nil
}

func (tl *List) Metadata() map[string]string {
	return tl.ctx.Metadata()
}

// ShuffleStartPos returns playbackPos — the boundary between played and unplayed tracks.
// Tracks before this index in playbackOrder are "already played."
func (tl *List) ShuffleStartPos() int {
	if !tl.shuffled {
		return 0
	}
	return tl.playbackPos
}

// ensurePlaybackOrder loads all pages and builds the identity playback order if not yet built.
func (tl *List) ensurePlaybackOrder(ctx context.Context) error {
	if !tl.detachedIncomplete && tl.playbackOrder != nil && tl.tracks.len() == len(tl.playbackOrder)+len(tl.dropped) {
		return nil
	}

	iter := tl.tracks.iterStart()
	for iter.next(ctx) {
		// consume all pages
	}
	if err := iter.error(); err != nil {
		return fmt.Errorf("failed fetching all tracks: %w", err)
	}

	tl.buildPlaybackOrder()
	tl.detachedIncomplete = false
	return nil
}

// buildPlaybackOrder (re)builds the identity playback order for all currently loaded tracks.
func (tl *List) buildPlaybackOrder() {
	n := tl.tracks.len()
	if len(tl.playbackOrder) == 0 {
		tl.playbackOrder = make([]int, 0, n)
		for i := 0; i < n; i++ {
			if _, ok := tl.dropped[i]; ok {
				continue
			}
			tl.playbackOrder = append(tl.playbackOrder, i)
		}
		return
	}
	seen := make(map[int]struct{}, len(tl.playbackOrder))
	kept := make([]int, 0, n)
	for _, ctxIdx := range tl.playbackOrder {
		if ctxIdx < 0 || ctxIdx >= n {
			continue
		}
		if _, ok := tl.dropped[ctxIdx]; ok {
			continue
		}
		if _, ok := seen[ctxIdx]; ok {
			continue
		}
		seen[ctxIdx] = struct{}{}
		kept = append(kept, ctxIdx)
	}
	for i := 0; i < n; i++ {
		if _, ok := tl.dropped[i]; ok {
			continue
		}
		if _, ok := seen[i]; ok {
			continue
		}
		kept = append(kept, i)
	}
	tl.playbackOrder = kept
}

// extendPlaybackOrder extends the playback order for newly loaded pages without rebuilding.
func (tl *List) extendPlaybackOrder() {
	n := tl.tracks.len()
	if tl.playbackOrder == nil {
		tl.playbackOrder = make([]int, 0, n)
	}
	covered := len(tl.playbackOrder) + len(tl.dropped)
	if covered < 0 {
		covered = 0
	}
	for i := covered; i < n; i++ {
		if _, ok := tl.dropped[i]; ok {
			continue
		}
		tl.playbackOrder = append(tl.playbackOrder, i)
	}
}

// contextTrackAt returns the track at the given context index, fetching pages if needed.
func (tl *List) contextTrackAt(ctx context.Context, ctxIdx int) (*connectpb.ContextTrack, error) {
	for tl.tracks.len() <= ctxIdx {
		if _, err := tl.tracks.fetchNextPage(ctx); err != nil {
			return nil, err
		}
		tl.extendPlaybackOrder()
	}
	return tl.tracks.list[ctxIdx].item, nil
}

func (tl *List) TrySeek(ctx context.Context, f func(track *connectpb.ContextTrack) bool) error {
	if err := tl.Seek(ctx, f); err != nil {
		tl.log.WithError(err).Warnf("failed seeking to track in context %s", tl.ctx.Uri())

		tl.tracks.clear()
		tl.playbackOrder = nil
		tl.dropped = nil
		tl.playbackPos = -1
	}

	return nil
}

func (tl *List) Seek(ctx context.Context, f func(*connectpb.ContextTrack) bool) error {
	if err := tl.ensurePlaybackOrder(ctx); err != nil {
		return fmt.Errorf("failed loading tracks for seek: %w", err)
	}

	for i, ctxIdx := range tl.playbackOrder {
		if f(tl.tracks.list[ctxIdx].item) {
			tl.playbackPos = i
			return nil
		}
	}

	return fmt.Errorf("could not find track")
}

func (tl *List) AllTracks(ctx context.Context) []*connectpb.ProvidedTrack {
	if err := tl.ensurePlaybackOrder(ctx); err != nil {
		tl.log.WithError(err).Error("failed loading all tracks")
		return nil
	}

	tracks := make([]*connectpb.ProvidedTrack, 0, len(tl.playbackOrder))
	for _, ctxIdx := range tl.playbackOrder {
		tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), tl.tracks.list[ctxIdx].item))
	}
	return tracks
}

const MaxTracksInContext = 32

func (tl *List) maxTracks() int {
	if tl.maxTracksInContext <= 0 {
		return MaxTracksInContext
	}
	return tl.maxTracksInContext
}

// UpcomingTracks returns the next n tracks from the playback order after the current track.
// This is the authoritative "up next" queue — no derivation, no caching, no seen maps.
// Queue items (AddToQueue/SetQueue) are returned first, then playback order tracks.
func (tl *List) UpcomingTracks(ctx context.Context, n int) []*connectpb.ProvidedTrack {
	if n <= 0 {
		return nil
	}

	maxT := n
	tracks := make([]*connectpb.ProvidedTrack, 0, maxT)

	// Queue items first
	if len(tl.queue) > 0 {
		queue := tl.queue
		if tl.playingQueue {
			queue = queue[1:] // skip currently-playing queue item
		}
		for i := 0; i < len(queue) && len(tracks) < maxT; i++ {
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), queue[i]))
		}
		if len(tracks) >= maxT {
			return tracks
		}
	}

	// Playback order tracks after current position
	if tl.hasUpcomingOrder() {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		for i := tl.playbackPos + 1; i < len(tl.playbackOrder) && len(tracks) < maxT; i++ {
			ctxIdx := tl.playbackOrder[i]
			track, err := tl.contextTrackAt(ctx, ctxIdx)
			if err != nil {
				break
			}
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), track))
		}
	}

	return tracks
}

// UpcomingTracksLoaded returns the next n tracks from already-loaded pages only.
// Unlike UpcomingTracks it never triggers a page fetch, so it is safe on the
// state-mutating goroutine where blocking network I/O is unacceptable.
func (tl *List) UpcomingTracksLoaded(n int) []*connectpb.ProvidedTrack {
	if n <= 0 {
		return nil
	}

	tracks := make([]*connectpb.ProvidedTrack, 0, n)

	if len(tl.queue) > 0 {
		queue := tl.queue
		if tl.playingQueue {
			queue = queue[1:]
		}
		for i := 0; i < len(queue) && len(tracks) < n; i++ {
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), queue[i]))
		}
		if len(tracks) >= n {
			return tracks
		}
	}

	if tl.hasUpcomingOrder() {
		loaded := tl.tracks.len()
		for i := tl.playbackPos + 1; i < len(tl.playbackOrder) && len(tracks) < n; i++ {
			ctxIdx := tl.playbackOrder[i]
			if ctxIdx >= loaded {
				break
			}
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), tl.tracks.list[ctxIdx].item))
		}
	}

	return tracks
}

// WrapPlaybackFromCurrent reorders the playback order so the current track is first
// and remaining tracks wrap around once. After this, playbackPos is 0 and
// UpcomingTracks returns the wrapped queue. Call once at context load time.
func (tl *List) WrapPlaybackFromCurrent() {
	if tl.playbackOrder == nil || tl.playbackPos <= 0 {
		return
	}
	tail := tl.playbackOrder[tl.playbackPos:]
	head := tl.playbackOrder[:tl.playbackPos]
	tl.playbackOrder = append(tail, head...)
	tl.playbackPos = 0
}

func (tl *List) PrevTracks() []*connectpb.ProvidedTrack {
	maxT := tl.maxTracks()

	if tl.playingQueue || tl.playbackPos < 0 || tl.playbackOrder == nil {
		return nil
	}

	count := min(tl.playbackPos, maxT)
	tracks := make([]*connectpb.ProvidedTrack, 0, count)

	for i := tl.playbackPos - count; i < tl.playbackPos; i++ {
		if i < 0 || i >= len(tl.playbackOrder) {
			continue
		}
		ctxIdx := tl.playbackOrder[i]
		if ctxIdx < tl.tracks.len() {
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), tl.tracks.list[ctxIdx].item))
		}
	}

	return tracks
}

func (tl *List) NextTracks(ctx context.Context, nextHint []*connectpb.ContextTrack) []*connectpb.ProvidedTrack {
	maxT := tl.maxTracks()
	tracks := make([]*connectpb.ProvidedTrack, 0, maxT)

	if len(tl.queue) > 0 {
		queue := tl.queue
		if tl.playingQueue {
			queue = queue[1:]
		}

		for i := 0; i < len(queue) && len(tracks) < maxT; i++ {
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), queue[i]))
		}
	}

	if nextHint != nil {
		queueLength := len(tl.queue)
		if tl.playingQueue {
			queueLength -= 1
		}
		for idx, curr := range nextHint {
			if idx < queueLength {
				continue
			}
			if !(len(tracks) < maxT) {
				break
			}

			delete(curr.Metadata, "is_queued")
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), curr))
		}
	} else {
		// Use playback order to get next tracks
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		if tl.hasUpcomingOrder() {
			for i := tl.playbackPos + 1; i < len(tl.playbackOrder) && len(tracks) < maxT; i++ {
				ctxIdx := tl.playbackOrder[i]
				track, err := tl.contextTrackAt(ctx, ctxIdx)
				if err != nil {
					break
				}
				tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), track))
			}
		} else {
			// Playback order not built yet — fall back to context-order iteration
			iter := tl.tracks.iterHere()
			for len(tracks) < maxT && iter.next(ctx) {
				curr := iter.get()
				tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), curr.item))
			}
			if err := iter.error(); err != nil {
				tl.log.WithError(err).Error("failed fetching next tracks")
			}
		}
	}

	return tracks
}

// NextTracksLoaded is the non-extending variant of NextTracks: it only reads
// already-loaded pages and never fetches.
func (tl *List) NextTracksLoaded(nextHint []*connectpb.ContextTrack) []*connectpb.ProvidedTrack {
	maxT := tl.maxTracks()
	tracks := make([]*connectpb.ProvidedTrack, 0, maxT)

	if len(tl.queue) > 0 {
		queue := tl.queue
		if tl.playingQueue {
			queue = queue[1:]
		}

		for i := 0; i < len(queue) && len(tracks) < maxT; i++ {
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), queue[i]))
		}
	}

	if nextHint != nil {
		queueLength := len(tl.queue)
		if tl.playingQueue {
			queueLength -= 1
		}
		for idx, curr := range nextHint {
			if idx < queueLength {
				continue
			}
			if !(len(tracks) < maxT) {
				break
			}

			delete(curr.Metadata, "is_queued")
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), curr))
		}
		return tracks
	}

	loaded := tl.tracks.len()
	if tl.hasUpcomingOrder() {
		for i := tl.playbackPos + 1; i < len(tl.playbackOrder) && len(tracks) < maxT; i++ {
			ctxIdx := tl.playbackOrder[i]
			if ctxIdx >= loaded {
				break
			}
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), tl.tracks.list[ctxIdx].item))
		}
	} else {
		// Playback order not built yet — fall back to context order over loaded pages
		start := tl.tracks.pos + 1
		if start < 0 {
			start = 0
		}
		for i := start; i < loaded && len(tracks) < maxT; i++ {
			tracks = append(tracks, librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), tl.tracks.list[i].item))
		}
	}

	return tracks
}

func (tl *List) Index() *connectpb.ContextIndex {
	if tl.playingQueue {
		return &connectpb.ContextIndex{}
	}

	if tl.playbackPos < 0 || tl.playbackOrder == nil || tl.playbackPos >= len(tl.playbackOrder) {
		return &connectpb.ContextIndex{}
	}

	ctxIdx := tl.playbackOrder[tl.playbackPos]
	if ctxIdx >= 0 && ctxIdx < tl.tracks.len() {
		curr := tl.tracks.list[ctxIdx]
		return &connectpb.ContextIndex{Page: uint32(curr.pageIdx), Track: uint32(curr.itemIdx)}
	}
	return &connectpb.ContextIndex{}
}

func (tl *List) current() *connectpb.ContextTrack {
	if tl.playingQueue {
		return tl.queue[0]
	}

	if tl.playbackPos < 0 || tl.playbackOrder == nil || tl.playbackPos >= len(tl.playbackOrder) {
		return nil
	}

	ctxIdx := tl.playbackOrder[tl.playbackPos]
	if ctxIdx < tl.tracks.len() {
		return tl.tracks.list[ctxIdx].item
	}
	return nil
}

func (tl *List) CurrentTrack() *connectpb.ProvidedTrack {
	item := tl.current()
	if item == nil {
		return nil
	}
	return librespot.ContextTrackToProvidedTrack(tl.ctx.Type(), item)
}

func (tl *List) hasUpcomingOrder() bool {
	return tl.playbackOrder != nil && (tl.playbackPos >= 0 || (tl.playingQueue && tl.playbackPos == -1))
}

// GoBeforeStart positions playback before the first context track.
func (tl *List) GoBeforeStart(ctx context.Context) bool {
	if err := tl.ensurePlaybackOrder(ctx); err != nil {
		tl.log.WithError(err).Error("failed building playback order for go before start")
		return false
	}
	if len(tl.playbackOrder) == 0 {
		return false
	}
	tl.playbackPos = -1
	return true
}

func (tl *List) GoStart(ctx context.Context) bool {
	if err := tl.ensurePlaybackOrder(ctx); err != nil {
		tl.log.WithError(err).Error("failed building playback order for go start")
		return false
	}

	if len(tl.playbackOrder) == 0 {
		return false
	}

	tl.playbackPos = 0
	return true
}

func (tl *List) PeekNext(ctx context.Context) *connectpb.ContextTrack {
	if tl.playingQueue && len(tl.queue) > 1 {
		return tl.queue[1]
	} else if !tl.playingQueue && len(tl.queue) > 0 {
		return tl.queue[0]
	}

	// Look ahead in playback order
	if tl.hasUpcomingOrder() {
		nextPos := tl.playbackPos + 1
		if nextPos < len(tl.playbackOrder) {
			ctxIdx := tl.playbackOrder[nextPos]
			track, err := tl.contextTrackAt(ctx, ctxIdx)
			if err == nil {
				return track
			}
		}
		return nil
	}

	// Fallback: context order iteration
	iter := tl.tracks.iterHere()
	if iter.next(ctx) {
		return iter.get().item
	}

	return nil
}

// PeekNextLoaded is the non-extending variant of PeekNext: it returns nil
// instead of fetching when the next track is not on an already-loaded page.
func (tl *List) PeekNextLoaded() *connectpb.ContextTrack {
	if tl.playingQueue && len(tl.queue) > 1 {
		return tl.queue[1]
	} else if !tl.playingQueue && len(tl.queue) > 0 {
		return tl.queue[0]
	}

	if tl.hasUpcomingOrder() {
		nextPos := tl.playbackPos + 1
		if nextPos < len(tl.playbackOrder) {
			ctxIdx := tl.playbackOrder[nextPos]
			if ctxIdx < tl.tracks.len() {
				return tl.tracks.list[ctxIdx].item
			}
		}
		return nil
	}

	start := tl.tracks.pos + 1
	if start >= 0 && start < tl.tracks.len() {
		return tl.tracks.list[start].item
	}

	return nil
}

func (tl *List) GoNext(ctx context.Context) bool {
	if tl.playingQueue {
		tl.queue = tl.queue[1:]
	}

	if len(tl.queue) > 0 {
		tl.playingQueue = true
		return true
	}

	tl.playingQueue = false

	// Extend playback order for any newly loaded pages
	tl.extendPlaybackOrder()

	tl.playbackPos++

	if tl.playbackOrder != nil && tl.playbackPos < len(tl.playbackOrder) {
		return true
	}

	// Need more tracks — try fetching next page
	if _, err := tl.tracks.fetchNextPage(ctx); err == nil {
		tl.extendPlaybackOrder()
		if tl.playbackPos < len(tl.playbackOrder) {
			return true
		}
	}

	// No more tracks
	tl.playbackPos = len(tl.playbackOrder) - 1
	return false
}

func (tl *List) GoPrev() bool {
	if tl.playingQueue {
		if tl.playbackPos < 0 {
			return false
		}
		tl.playingQueue = false
		// Don't change playbackPos — it was never advanced during queue playback
		return true
	}

	if tl.playbackPos > 0 {
		tl.playbackPos--
		return true
	}

	return false
}

func (tl *List) AddToQueue(track *connectpb.ContextTrack) {
	if track.Metadata == nil {
		track.Metadata = make(map[string]string)
	}

	track.Metadata["is_queued"] = "true"
	tl.queue = append(tl.queue, track)
}

// visibleQueue returns the "up next" entries the embedder sees, plus the
// absolute index of the first visible entry in tl.queue. When a queue entry
// is currently playing (playingQueue), queue[0] is not part of the view.
func (tl *List) visibleQueue() (offset int) {
	if tl.playingQueue {
		return 1
	}
	return 0
}

// RemoveFromQueue deletes the up-next entry at the given visible position
// (0 = first entry shown by UpcomingTracks/NextTracksLoaded). Returns false
// when the index is out of range.
func (tl *List) RemoveFromQueue(index int) bool {
	i := index + tl.visibleQueue()
	if index < 0 || i >= len(tl.queue) {
		return false
	}

	tl.queue = append(tl.queue[:i], tl.queue[i+1:]...)
	if len(tl.queue) == 0 {
		tl.playingQueue = false
	}
	return true
}

// ReorderQueue moves the up-next entry at `from` to position `to`, both
// addressed in the same visible-view indexing as RemoveFromQueue.
func (tl *List) ReorderQueue(from, to int) bool {
	offset := tl.visibleQueue()
	f, t := from+offset, to+offset
	if from < 0 || to < 0 || f >= len(tl.queue) || t >= len(tl.queue) || f == t {
		return false
	}

	entry := tl.queue[f]
	tl.queue = append(tl.queue[:f], tl.queue[f+1:]...)
	tl.queue = append(tl.queue[:t], append([]*connectpb.ContextTrack{entry}, tl.queue[t:]...)...)
	return true
}

// GoToQueueEntry starts playback at the up-next entry `index` (visible-view
// addressing): every entry before it is discarded and the entry is promoted
// to the current position, mirroring how a queue transfer promotes queue[0].
// Playback of the promoted entry is driven by the embedder reloading the
// current track afterwards.
func (tl *List) GoToQueueEntry(index int) bool {
	i := index + tl.visibleQueue()
	if index < 0 || i >= len(tl.queue) {
		return false
	}

	tl.queue = tl.queue[i:]
	tl.playingQueue = true
	return true
}

func (tl *List) UpNextManualCount() int {
	if len(tl.queue) == 0 {
		return 0
	}
	if tl.playingQueue {
		return max(0, len(tl.queue)-1)
	}
	return len(tl.queue)
}

func (tl *List) ReorderUpNext(from, to int) bool {
	if from < 0 || to < 0 || from == to {
		return false
	}
	q := tl.UpNextManualCount()
	if from < q && to < q {
		return tl.ReorderQueue(from, to)
	}
	if from < q || to < q {
		return false
	}
	if !tl.hasUpcomingOrder() {
		return false
	}
	f := tl.playbackPos + 1 + (from - q)
	t := tl.playbackPos + 1 + (to - q)
	if f <= tl.playbackPos || t <= tl.playbackPos || f >= len(tl.playbackOrder) || t >= len(tl.playbackOrder) {
		return false
	}
	entry := tl.playbackOrder[f]
	if f < t {
		copy(tl.playbackOrder[f:t], tl.playbackOrder[f+1:t+1])
		tl.playbackOrder[t] = entry
	} else {
		copy(tl.playbackOrder[t+1:f+1], tl.playbackOrder[t:f])
		tl.playbackOrder[t] = entry
	}
	return true
}

func (tl *List) RemoveUpNext(index int) bool {
	if index < 0 {
		return false
	}
	q := tl.UpNextManualCount()
	if index < q {
		return tl.RemoveFromQueue(index)
	}
	if !tl.hasUpcomingOrder() {
		return false
	}
	pos := tl.playbackPos + 1 + (index - q)
	if pos <= tl.playbackPos || pos >= len(tl.playbackOrder) {
		return false
	}
	if tl.dropped == nil {
		tl.dropped = make(map[int]struct{})
	}
	tl.dropped[tl.playbackOrder[pos]] = struct{}{}
	tl.playbackOrder = append(tl.playbackOrder[:pos], tl.playbackOrder[pos+1:]...)
	return true
}

func (tl *List) SetQueue(_ []*connectpb.ContextTrack, next []*connectpb.ContextTrack) {
	if tl.playingQueue {
		tl.queue = tl.queue[:1]
	} else {
		tl.queue = nil
	}

	for _, track := range next {
		if queued := track.Metadata["is_queued"]; queued != "true" {
			break
		}

		tl.queue = append(tl.queue, track)
	}
}

func (tl *List) SetPlayingQueue(val bool) {
	tl.playingQueue = len(tl.queue) > 0 && val
}

// UpcomingQueue returns a shallow copy of the manually queued tracks still to
// play, excluding the currently playing queue entry. It never fetches pages or
// modifies playbackOrder.
func (tl *List) UpcomingQueue() []*connectpb.ContextTrack {
	if tl.playingQueue {
		if len(tl.queue) <= 1 {
			return nil
		}
		return slices.Clone(tl.queue[1:])
	}
	return slices.Clone(tl.queue)
}

func (tl *List) ToggleShuffle(ctx context.Context, shuffle bool) error {
	if shuffle == tl.shuffled {
		return nil
	}

	if shuffle {
		if err := tl.ensurePlaybackOrder(ctx); err != nil {
			return fmt.Errorf("failed loading tracks for shuffle: %w", err)
		}

		seed := rand.Uint64() + 1
		rnd := rand.New(rand.NewPCG(seed, seed))

		// Always shuffle only tracks AFTER the current position.
		// playbackOrder[:playbackPos+1] stays as-is (already played + current).
		// This ensures skipped tracks never reappear — once a track passes playbackPos,
		// it's in the played zone and can't return regardless of subsequent shuffles.
		upcoming := tl.playbackOrder[tl.playbackPos+1:]
		for i := len(upcoming) - 1; i > 0; i-- {
			j := rnd.IntN(i + 1)
			upcoming[i], upcoming[j] = upcoming[j], upcoming[i]
		}

		tl.shuffled = true
		tl.log.Debugf("shuffled playback order (len: %d, pos: %d)", len(tl.playbackOrder), tl.playbackPos)
		return nil

	} else {
		// Deshuffle: just toggle the flag. Don't modify playbackOrder or playbackPos.
		// UpcomingTracks() is the single source of truth for the queue and doesn't
		// depend on the shuffled flag. Modifying playbackOrder on deshuffle would
		// silently change the queue contents and size.
		tl.shuffled = false
		tl.log.Debugf("deshuffled (pos: %d)", tl.playbackPos)
		return nil
	}
}
