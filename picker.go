package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	pickerPageSize      = 50
	pickerAgeWidth      = 3
	hoursPerDay         = 24
	prefetchTailPercent = 3
	prefetchPercentBase = 100
	prefetchMinTailRows = 2
	pickerSkeletonRows  = 20
)

type prPageLoadedMsg struct {
	gen      uint64
	page     int
	prefetch bool
	data     trigger.Page
	err      error
}

type prPicker struct {
	gen         uint64
	loading     bool
	loadingMore bool
	prefetching bool
	prs         []trigger.Summary
	seen        map[string]struct{}
	nextPage    int
	hasMore     bool
	cachedNext  *trigger.Page
	err         error
	moreErr     error
	cursor      int
	scroll      int
	movedDown   bool
	advanceOn   bool
	selected    map[string]struct{}
}

func newPRPicker() prPicker {
	return prPicker{
		gen:         0,
		loading:     false,
		loadingMore: false,
		prefetching: false,
		prs:         nil,
		seen:        make(map[string]struct{}),
		nextPage:    1,
		hasMore:     false,
		cachedNext:  nil,
		err:         nil,
		moreErr:     nil,
		cursor:      0,
		scroll:      0,
		movedDown:   false,
		advanceOn:   false,
		selected:    make(map[string]struct{}),
	}
}

func (p *prPicker) startLoading() uint64 {
	p.gen++
	p.loading = true
	p.loadingMore = false
	p.prefetching = false
	p.prs = nil
	clear(p.seen)
	p.nextPage = 1
	p.hasMore = false
	p.cachedNext = nil
	p.err = nil
	p.moreErr = nil
	p.cursor = 0
	p.scroll = 0
	p.movedDown = false
	p.advanceOn = false
	clear(p.selected)
	return p.gen
}

// finishPage applies an arriving page response (initial, explicit next-page, or
// optimistic prefetch). Stale responses from an earlier picker session are
// ignored.
func (p *prPicker) finishPage(msg prPageLoadedMsg) {
	if msg.gen != p.gen {
		return
	}

	if msg.prefetch {
		p.prefetching = false
		if msg.err != nil {
			// Prefetch failures stay quiet; moving to the bottom will retry explicitly.
			if p.loadingMore {
				p.loadingMore = false
				p.advanceOn = false
				p.moreErr = msg.err
			}
			return
		}
		if p.loadingMore {
			p.loadingMore = false
			p.moreErr = nil
			p.appendPage(msg.data)
			return
		}
		pageCopy := msg.data
		p.cachedNext = &pageCopy
		return
	}

	if msg.page == 1 {
		p.loading = false
		p.err = msg.err
		p.moreErr = nil
		p.cachedNext = nil
		p.prs = nil
		clear(p.seen)
		if msg.err == nil {
			p.appendPage(msg.data)
		}
		p.cursor = 0
		p.scroll = 0
		p.advanceOn = false
		p.pruneSelection()
		return
	}

	p.loadingMore = false
	if msg.err != nil {
		p.moreErr = msg.err
		p.advanceOn = false
		return
	}
	p.moreErr = nil
	p.appendPage(msg.data)
}

func (p *prPicker) appendPage(page trigger.Page) {
	prevLen := len(p.prs)
	var added []trigger.Summary
	for _, s := range page.Items() {
		key := s.IdempotencyKey()
		if _, dup := p.seen[key]; dup {
			continue
		}
		p.seen[key] = struct{}{}
		added = append(added, s)
	}
	slices.SortFunc(added, func(a, b trigger.Summary) int {
		if c := cmp.Compare(b.Number(), a.Number()); c != 0 {
			return c
		}
		return cmp.Compare(a.Repo().FullName(), b.Repo().FullName())
	})
	p.prs = append(p.prs, added...)
	p.hasMore = page.HasMore()
	p.nextPage = page.NextPage()
	if p.advanceOn {
		p.advanceOn = false
		if len(p.prs) > prevLen && p.cursor < len(p.prs)-1 {
			p.cursor++
		}
	}
	if p.cursor >= len(p.prs) {
		p.cursor = max(0, len(p.prs)-1)
	}
}

func (p *prPicker) pruneSelection() {
	for key := range p.selected {
		if _, ok := p.seen[key]; !ok {
			delete(p.selected, key)
		}
	}
}

// reset clears the picker and invalidates any in-flight fetches for the next
// time it opens.
func (p *prPicker) reset() {
	p.gen++
	p.loading = false
	p.loadingMore = false
	p.prefetching = false
	p.cachedNext = nil
	p.err = nil
	p.moreErr = nil
	p.movedDown = false
	p.advanceOn = false
	clear(p.selected)
}

// moveUp moves the cursor up by one row and clears downward prefetch momentum.
func (p *prPicker) moveUp() {
	p.movedDown = false
	if len(p.prs) == 0 {
		return
	}
	p.cursor = max(0, p.cursor-1)
}

// moveDown moves the cursor down by one row. When already on the last loaded
// row and another page is available, it consumes the prefetched page
// synchronously if ready or reports that a live page fetch is required.
func (p *prPicker) moveDown() (needPage int, needPrefetch int) {
	p.movedDown = true
	if len(p.prs) == 0 || p.loading {
		return 0, 0
	}

	if p.cursor < len(p.prs)-1 {
		p.cursor++
		if p.shouldPrefetch() {
			p.prefetching = true
			return 0, p.nextPage
		}
		return 0, 0
	}

	// Already on the last loaded row.
	if !p.hasMore {
		return 0, 0
	}
	if p.cachedNext != nil {
		cached := *p.cachedNext
		p.cachedNext = nil
		p.advanceOn = true
		p.moreErr = nil
		p.appendPage(cached)
		if p.shouldPrefetch() {
			p.prefetching = true
			return 0, p.nextPage
		}
		return 0, 0
	}
	if p.loadingMore {
		return 0, 0
	}
	p.loadingMore = true
	p.moreErr = nil
	p.advanceOn = true
	if p.prefetching {
		// Upgrade the already in-flight prefetch into a visible loading state;
		// when it lands, finishPage will append immediately and advance cursor.
		return 0, 0
	}
	return p.nextPage, 0
}

// shouldPrefetch reports whether the cursor is moving downward inside the final
// 3% of loaded rows (at least 2 rows from the bottom) with another page
// available and no fetch/cache already active.
func (p *prPicker) shouldPrefetch() bool {
	if !p.movedDown || !p.hasMore || p.loading || p.loadingMore || p.prefetching || p.cachedNext != nil {
		return false
	}
	n := len(p.prs)
	if n == 0 || p.nextPage <= 0 {
		return false
	}
	tail := max(prefetchMinTailRows, int(math.Ceil(float64(n*prefetchTailPercent)/float64(prefetchPercentBase))))
	return p.cursor >= n-tail
}

func (p *prPicker) isBusy() bool {
	return p.loading || p.loadingMore
}

func (p *prPicker) toggleCurrent() {
	if len(p.prs) == 0 {
		return
	}
	key := p.prs[p.cursor].IdempotencyKey()
	if _, ok := p.selected[key]; ok {
		delete(p.selected, key)
		return
	}
	p.selected[key] = struct{}{}
}

func (p *prPicker) toggleAll() {
	if len(p.prs) == 0 {
		return
	}
	if len(p.selected) == len(p.prs) {
		clear(p.selected)
		return
	}
	for _, pr := range p.prs {
		p.selected[pr.IdempotencyKey()] = struct{}{}
	}
}

func (p *prPicker) selectedCount() int {
	return len(p.selected)
}

// chosenPRs returns all checked pull requests in list order. If none are
// checked, it falls back to the currently highlighted pull request.
func (p *prPicker) chosenPRs() []trigger.PullRequest {
	if len(p.prs) == 0 {
		return nil
	}
	if len(p.selected) == 0 {
		return []trigger.PullRequest{p.prs[p.cursor].PullRequest}
	}
	chosen := make([]trigger.PullRequest, 0, len(p.selected))
	for _, summary := range p.prs {
		if _, ok := p.selected[summary.IdempotencyKey()]; ok {
			chosen = append(chosen, summary.PullRequest)
		}
	}
	return chosen
}

func (p *prPicker) hasStatusRow() bool {
	return p.loadingMore || p.moreErr != nil
}

func (p *prPicker) syncScroll(visibleRows int) {
	total := len(p.prs)
	if p.hasStatusRow() {
		total++
	}
	if visibleRows <= 0 || total <= visibleRows {
		p.scroll = 0
		return
	}
	if p.cursor < p.scroll {
		p.scroll = p.cursor
	}
	focusBottom := p.cursor
	if p.hasStatusRow() && p.cursor == len(p.prs)-1 {
		focusBottom = len(p.prs)
	}
	if focusBottom >= p.scroll+visibleRows {
		p.scroll = focusBottom - visibleRows + 1
	}
	maxScroll := total - visibleRows
	if p.scroll > maxScroll {
		p.scroll = maxScroll
	}
}

func (m model) pickerPanel(l layout) []string {
	rows := l.taskRows
	if l.lowerRows > 0 {
		rows += l.lowerRows + panelFrameRows
	}
	if m.lastPollErr != nil {
		rows++
	}
	if len(m.questions) > 0 {
		rows++
	}

	hint := ""
	switch {
	case m.picker.loading:
		hint = "asking GitHub…"
	case len(m.picker.prs) > 0:
		more := ""
		if m.picker.hasMore {
			more = "+"
		}
		hint = fmt.Sprintf("%d selected · %d%s PRs", m.picker.selectedCount(), len(m.picker.prs), more)
		if m.picker.loadingMore {
			hint += " · loading more…"
		}
	}
	picker := m.picker
	picker.syncScroll(rows)
	width := l.width - panelFrameCols
	body := m.underScene(m.pickerLines(picker, rows, width), rows, width)
	return m.panel("Pick Pull Requests", tint(slate500, hint), body, l.width, rows, borderLook{energy: 1, pulse: 0, pulseColor: emerald})
}

func (m model) pickerLines(p prPicker, rows, width int) []string {
	if p.loading {
		return m.pickerSkeleton(rows, width)
	}
	if p.err != nil {
		return []string{
			"",
			tint(rose, "▲ Failed to fetch PRs: "+errorText(p.err)),
			"",
			tint(slate500, "Press r to retry or esc to go back."),
		}
	}
	if len(p.prs) == 0 {
		return []string{"", tint(slate500, "No pull requests found in the watched repositories.")}
	}

	activeKeys := m.activeTaskKeys()
	var cols pickerColumns
	for _, pr := range p.prs {
		cols.ref = max(cols.ref, visibleWidth(m.prRef(pr.PullRequest, white)))
		cols.author = max(cols.author, visibleWidth(author(pr.Author(), 0)))
	}
	end := min(len(p.prs), p.scroll+rows)
	lines := make([]string, 0, rows)
	for i := p.scroll; i < end; i++ {
		key := p.prs[i].IdempotencyKey()
		_, checked := p.selected[key]
		_, active := activeKeys[key]
		lines = append(lines, m.pickerRow(p.prs[i], i == p.cursor, checked, active, cols, width))
	}
	if p.hasStatusRow() && len(lines) < rows {
		lines = append(lines, m.pickerTailStatus(p, width))
	}
	return lines
}

func (m model) pickerTailStatus(p prPicker, width int) string {
	if p.loadingMore {
		return fit("  "+tint(sky, m.spinner(0))+" "+tint(slate400, "Loading more pull requests…"), width)
	}
	return fit("  "+tint(rose, "▲ Could not load more PRs: "+errorText(p.moreErr))+"  "+tint(slate500, "(↓ to retry)"), width)
}

// pickerSkeleton stands in for the list while it loads: bars shaped like rows,
// with light sweeping down across them.
func (m model) pickerSkeleton(rows, width int) []string {
	const (
		refBar    = 6
		minTitle  = 24
		titleVary = 31
		stagger   = 7
		slant     = 3.0
		speed     = 60.0
		reach     = 14.0
	)
	count := min(rows, pickerSkeletonRows)
	sweep := math.Mod(m.seconds()*speed, float64(width)+float64(rows)*slant)
	lines := make([]string, 0, count)
	for y := range count {
		title := minTitle + (y*stagger*stagger)%titleVary
		row := "  ○  " + strings.Repeat("▆", refBar) + "  " + strings.Repeat("▆", title)
		fade := float64(y) / float64(count)
		lines = append(lines, paint(fit(row, width), func(x int) rgb {
			lit := bump(float64(x)+float64(y)*slant, sweep, reach)
			return slate800.mix(slate600, lit).mix(m.night, fade)
		}))
	}
	return lines
}

// pickerColumns are the widths that line rows up: the widest reference and the
// widest author.
type pickerColumns struct {
	ref    int
	author int
}

func (m model) pickerRow(s trigger.Summary, focused, checked, active bool, cols pickerColumns, width int) string {
	const (
		barDrift = 0.25
		lift     = 0.35
	)
	bar, mark := " ", tint(slate600, "○")
	refColor, titleColor := slate400, slate400
	if checked {
		mark = tint(emerald, "◉")
		refColor, titleColor = emerald, slate200
	}
	if focused {
		bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
		refColor, titleColor = refColor.mix(white, lift*2), white
	}

	title := oneLine(s.Title())
	if title == "" {
		title = "(untitled)"
	}
	left := bar + " " + mark + "  " + pad(m.prRef(s.PullRequest, refColor), cols.ref) + "  " + tint(titleColor, title)

	var tags []string
	if active {
		tags = append(tags, tint(sky, m.spinner(0)+" REVIEWING"))
	}
	switch s.State() {
	case trigger.PRStateMerged:
		tags = append(tags, tint(purple, "MERGED"))
	case trigger.PRStateClosed:
		tags = append(tags, tint(rose, "CLOSED"))
	case trigger.PRStateOpen:
		if s.Draft() {
			tags = append(tags, tint(amber, "DRAFT"))
		}
	}
	if cols.author > 0 {
		tags = append(tags, pad(author(s.Author(), 0), cols.author))
	}
	if !s.UpdatedAt().IsZero() {
		age := formatRelativeAge(m.now, s.UpdatedAt())
		tags = append(tags, strings.Repeat(" ", max(0, pickerAgeWidth-visibleWidth(age)))+tint(slate600, age))
	}
	row := spread(left, strings.Join(tags, "  "), width)
	if focused {
		return onBackground(slate800, row)
	}
	return row
}

func (m model) pickerFooter(width int) string {
	enterLabel := "review this one"
	if n := m.picker.selectedCount(); n > 0 {
		enterLabel = fmt.Sprintf("review %d", n)
	}
	keys := strings.Join([]string{
		keyHelp("enter", "") + tint(emerald, enterLabel),
		keyHelp("space", "select"),
		keyHelp("a", "all"),
		keyHelp("↑↓", "move"),
		keyHelp("r", "refresh"),
		keyHelp("esc", "back"),
	}, "  ")

	position := ""
	if n := len(m.picker.prs); n > 0 && !m.picker.loading {
		more := ""
		if m.picker.hasMore {
			more = "+"
		}
		position = tint(slate500, fmt.Sprintf("%d/%d%s", m.picker.cursor+1, n, more))
	}
	return spread(keys, position, width)
}

func (m model) activeTaskKeys() map[string]struct{} {
	keys := make(map[string]struct{})
	for _, t := range m.tasks {
		switch t.Status() {
		case loop.StatusPending, loop.StatusRunning:
			keys[t.PR().IdempotencyKey()] = struct{}{}
		case loop.StatusSuccess, loop.StatusError:
		}
	}
	return keys
}

func formatRelativeAge(now, at time.Time) string {
	d := max(0, now.Sub(at))
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < hoursPerDay*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours())/hoursPerDay)
	}
}
