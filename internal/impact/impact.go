package impact

import (
	"container/heap"
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/gitinfo"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/models"
	"github.com/wooring12/code-impact/internal/ontology"
	"github.com/wooring12/code-impact/internal/search"
)

type Rule struct {
	Direction string
	Kind      string
	Weight    float64
	Label     string
}

// Rules defines traversal weights along impact propagation directions.
var Rules = []Rule{
	{"in", "calls", 0.85, "called by"},
	{"in", "dispatches", 0.85, "command sent from"},
	{"in", "instantiates", 0.6, "instantiated by"},
	{"in", "overrides", 0.9, "overridden by"},
	{"out", "overrides", 0.9, "overrides"},
	{"out", "exposes", 1.0, "exposed as API"},
	{"in", "exposes", 0.9, "implemented by"},
	{"in", "http_calls", 0.95, "called from UI"},
	{"out", "writes_table", 0.8, "writes table"},
	{"in", "reads_table", 0.6, "table read by"},
	{"in", "maps_table", 0.6, "table mapped by entity"},
	{"in", "routes_to", 0.9, "shown at UI route"},
	{"in", "resolves", 0.9, "data loaded for UI route"},
	{"in", "renders", 0.7, "embedded in screen"},
	{"in", "injects", 0.4, "injected into"},
}

// ClassKinds enumerates type/class node kinds.
var ClassKinds = map[string]bool{
	"class": true, "interface": true, "enum": true, "record": true,
	"ts_component": true, "ts_service": true, "ts_resolver": true, "ts_class": true,
}

// CallableKinds enumerates method/constructor node kinds.
var CallableKinds = map[string]bool{
	"method": true, "constructor": true, "ts_method": true,
}

var (
	hunkNewRE = regexp.MustCompile(`@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)
	hunkOldRE = regexp.MustCompile(`@@ -(\d+)(?:,(\d+))? \+`)
)

// Seed captures an initial impact score and explanation.
type Seed struct {
	Score float64
	Why   string
}

// LineRange is an inclusive 1-based line interval.
type LineRange struct {
	Start int
	End   int
}

// Options tunes graph expansion, pruning, co-change, and reranking.
type Options struct {
	MaxDepth     int
	MinScore     float64
	TopK         int
	HubThreshold int
	HubKeep      int
	MaxNodes     int
	UseRerank    bool
	UseCochange  bool
	WithOntology bool
	Query        string
}

// DefaultOptions returns standard pruning and scoring defaults.
func DefaultOptions() Options {
	return Options{
		MaxDepth:     10,
		MinScore:     0.25,
		TopK:         40,
		HubThreshold: 25,
		HubKeep:      12,
		MaxNodes:     800,
		UseRerank:    true,
		UseCochange:  true,
		WithOntology: true,
	}
}

// Short produces a compact human-readable symbol identifier matching Python impact.short().
func Short(n graph.Node) string {
	q := n.QName
	if n.Kind == "method" || n.Kind == "constructor" {
		if cls, rest, ok := strings.Cut(q, "#"); ok {
			clsParts := strings.Split(cls, ".")
			methName, _, _ := strings.Cut(rest, "(")
			return clsParts[len(clsParts)-1] + "#" + methName
		}
	}
	if strings.HasPrefix(q, "ts:") {
		if _, rest, ok := strings.Cut(q, "#"); ok {
			return rest
		}
	}
	if strings.HasPrefix(q, "endpoint:") || strings.HasPrefix(q, "table:") {
		if _, rest, ok := strings.Cut(q, ":"); ok {
			return rest
		}
	}
	if strings.HasPrefix(q, "route:") {
		return "route " + n.Name
	}
	parts := strings.Split(q, ".")
	return parts[len(parts)-1]
}

// ParseDiff extracts new-side changed line ranges per relative file path.
func ParseDiff(diff string) map[string][]LineRange {
	files := make(map[string][]LineRange)
	var cur, old string
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "--- ") {
			old = strings.TrimPrefix(strings.TrimSpace(line[4:]), "a/")
		} else if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimSpace(line[4:])
			if p == "/dev/null" {
				cur = ""
				if old != "" && old != "/dev/null" {
					files[old] = []LineRange{{1, 1_000_000_000}}
				}
			} else {
				cur = strings.TrimPrefix(p, "b/")
				if _, ok := files[cur]; !ok {
					files[cur] = nil
				}
			}
		} else if strings.HasPrefix(line, "@@") && cur != "" {
			if m := hunkNewRE.FindStringSubmatch(line); m != nil {
				start, _ := strconv.Atoi(m[1])
				cnt := 1
				if m[2] != "" {
					cnt, _ = strconv.Atoi(m[2])
				}
				files[cur] = append(files[cur], LineRange{start, start + max(cnt, 1) - 1})
			}
		}
	}
	return files
}

// ParseDiffOld maps unified diff hunks to pre-change line ranges per relative file path.
func ParseDiffOld(diff string) map[string][]LineRange {
	files := make(map[string][]LineRange)
	var cur string
	hasCur := false
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "--- ") {
			p := strings.TrimSpace(line[4:])
			if p == "/dev/null" {
				cur = ""
				hasCur = false
			} else {
				cur = strings.TrimPrefix(p, "a/")
				hasCur = true
				if _, ok := files[cur]; !ok {
					files[cur] = []LineRange{}
				}
			}
		} else if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimSpace(line[4:])
			if !hasCur && p != "/dev/null" {
				np := strings.TrimPrefix(p, "b/")
				if _, ok := files[np]; !ok {
					files[np] = []LineRange{}
				}
			}
		} else if strings.HasPrefix(line, "@@") && hasCur {
			if m := hunkOldRE.FindStringSubmatch(line); m != nil {
				start, _ := strconv.Atoi(m[1])
				cnt := 1
				if m[2] != "" {
					cnt, _ = strconv.Atoi(m[2])
				}
				if cnt > 0 {
					files[cur] = append(files[cur], LineRange{start, start + cnt - 1})
				} else {
					files[cur] = append(files[cur], LineRange{start, start + 1})
				}
			}
		}
	}
	return files
}

// ChangedSymbols finds callable nodes overlapping pre-change line ranges, falling back to innermost enclosing class.
func ChangedSymbols(g *graph.Graph, repo, path string, ranges []LineRange) ([]graph.Node, error) {
	rows, err := g.QueryNodes(
		"SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE repo=? AND path=?",
		repo, path,
	)
	if err != nil {
		return nil, err
	}
	outMap := make(map[int64]graph.Node)
	for _, rg := range ranges {
		var hit []graph.Node
		for _, r := range rows {
			if CallableKinds[r.Kind] && r.StartLine <= rg.End && r.EndLine >= rg.Start {
				hit = append(hit, r)
			}
		}
		if len(hit) == 0 {
			var cls []graph.Node
			for _, r := range rows {
				if ClassKinds[r.Kind] && r.StartLine <= rg.Start && rg.Start <= r.EndLine {
					cls = append(cls, r)
				}
			}
			sort.Slice(cls, func(i, j int) bool {
				return (cls[i].EndLine - cls[i].StartLine) < (cls[j].EndLine - cls[j].StartLine)
			})
			if len(cls) > 0 {
				hit = cls[:1]
			}
		}
		for _, r := range hit {
			outMap[r.ID] = r
		}
	}
	out := make([]graph.Node, 0, len(outMap))
	for _, r := range outMap {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartLine < out[j].StartLine
	})
	return out, nil
}

// SeedsFromDiff turns unified diff ranges into impact seeds.
func SeedsFromDiff(g *graph.Graph, diff, repo string) (map[int64]Seed, error) {
	seeds := make(map[int64]Seed)
	for path, ranges := range ParseDiff(diff) {
		var rows []graph.Node
		var err error
		if repo != "" {
			rows, err = g.QueryNodes("SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE path=? AND repo=?", path, repo)
		} else {
			rows, err = g.QueryNodes("SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE path=?", path)
		}
		if err != nil || len(rows) == 0 {
			continue
		}
		if len(ranges) == 0 {
			ranges = []LineRange{{1, 1_000_000_000}}
		}
		for _, rg := range ranges {
			var hit []graph.Node
			for _, r := range rows {
				if CallableKinds[r.Kind] && r.StartLine <= rg.End && r.EndLine >= rg.Start {
					hit = append(hit, r)
				}
			}
			if len(hit) == 0 {
				var cls []graph.Node
				for _, r := range rows {
					if ClassKinds[r.Kind] && r.StartLine <= rg.Start && rg.Start <= r.EndLine {
						cls = append(cls, r)
					}
				}
				sort.Slice(cls, func(i, j int) bool {
					return (cls[i].EndLine - cls[i].StartLine) < (cls[j].EndLine - cls[j].StartLine)
				})
				if len(cls) > 0 {
					hit = cls[:1]
				}
			}
			for _, r := range hit {
				seeds[r.ID] = Seed{Score: 1.0, Why: fmt.Sprintf("changed in diff (%s:%d-%d)", path, rg.Start, rg.End)}
			}
		}
	}
	return seeds, nil
}

// SeedsFromSymbols resolves explicit symbol names into seeds and records ambiguities.
func SeedsFromSymbols(g *graph.Graph, symbols []string) (map[int64]Seed, map[string][]string, error) {
	seeds := make(map[int64]Seed)
	ambiguous := make(map[string][]string)
	for _, s := range symbols {
		rows, err := g.Lookup(s, nil, 10)
		if err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 {
			ambiguous[s] = []string{}
			continue
		}
		if len(rows) > 1 && rows[0].QName != s {
			qnames := make([]string, len(rows))
			for i, r := range rows {
				qnames[i] = r.QName
			}
			ambiguous[s] = qnames
		}
		limit := min(3, len(rows))
		for _, r := range rows[:limit] {
			seeds[r.ID] = Seed{Score: 1.0, Why: "given symbol " + s}
		}
	}
	return seeds, ambiguous, nil
}

// SeedsFromQuery runs hybrid code search + optional rerank to discover initial impact seeds.
func SeedsFromQuery(ctx context.Context, cfg config.Settings, g *graph.Graph, query string, k int) (map[int64]Seed, map[string]any, error) {
	if k <= 0 {
		k = 15
	}
	res, err := search.Hybrid(ctx, cfg, query, k, nil, "", "both", 60)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(res.Hits))
	for i, h := range res.Hits {
		ids[i] = h.ID
	}
	rows, err := g.Nodes(ids)
	if err != nil {
		return nil, nil, err
	}
	var hits []search.Hit
	var docs []string
	for _, h := range res.Hits {
		if r, ok := rows[h.ID]; ok {
			hits = append(hits, h)
			docs = append(docs, search.DocText(r))
		}
	}
	rrScores, rrErr := models.Rerank(ctx, cfg, query, docs)
	hasRR := rrErr == nil && len(rrScores) == len(hits)

	type scoredHit struct {
		hit    search.Hit
		rr     float64
		hasRR  bool
		sortBy float64
	}
	ranked := make([]scoredHit, len(hits))
	for i, h := range hits {
		var rrVal float64
		sortKey := h.RRF
		if hasRR {
			rrVal = rrScores[i]
			sortKey = rrVal
		}
		ranked[i] = scoredHit{hit: h, rr: rrVal, hasRR: hasRR, sortBy: sortKey}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].sortBy > ranked[j].sortBy
	})

	seeds := make(map[int64]Seed)
	searchSummary := make([]map[string]any, 0, len(ranked))
	for i, item := range ranked {
		var rrDisplay any
		if item.hasRR {
			rrDisplay = math.Round(item.rr*1000) / 1000
		}
		searchSummary = append(searchSummary, map[string]any{
			"symbol": Short(rows[item.hit.ID]),
			"rerank": rrDisplay,
		})
		if i < 3 || (item.hasRR && item.rr >= 0.2) {
			base := 0.5
			if item.hasRR {
				base = item.rr
			}
			srcSlice := item.hit.Sources
			if len(srcSlice) > 2 {
				srcSlice = srcSlice[:2]
			}
			rrText := "None"
			if item.hasRR {
				rrText = fmt.Sprintf("%.3f", item.rr)
			}
			seeds[item.hit.ID] = Seed{
				Score: 0.5 + 0.5*base,
				Why:   fmt.Sprintf("search hit (%s, rerank=%s)", strings.Join(srcSlice, ","), rrText),
			}
		}
	}
	info := map[string]any{
		"engines":       res.Engines,
		"engine_errors": res.Errors,
		"search_hits":   searchSummary,
	}
	return seeds, info, nil
}

type neighbor struct {
	id     int64
	label  string
	weight float64
}

// Neighbors computes impact-weighted outgoing neighbors for node n.
func Neighbors(g *graph.Graph, n graph.Node) ([]neighbor, error) {
	var out []neighbor
	for _, rule := range Rules {
		var edges []graph.Edge
		var err error
		if rule.Direction == "in" {
			edges, err = g.InEdges(n.ID, rule.Kind)
		} else {
			edges, err = g.OutEdges(n.ID, rule.Kind)
		}
		if err != nil {
			return nil, err
		}
		for _, e := range edges {
			out = append(out, neighbor{id: e.Other, label: rule.Label, weight: rule.Weight})
		}
	}
	if n.Kind == "ts_method" && n.HasParent {
		p, err := g.NodeByID(n.ParentID)
		if err == nil && p != nil && (p.Kind == "ts_component" || p.Kind == "ts_resolver") {
			out = append(out, neighbor{id: p.ID, label: "member of screen", weight: 0.8})
		}
	}
	if n.Kind == "method" && n.HasParent {
		tblEdges, err := g.OutEdges(n.ParentID, "maps_table")
		if err == nil {
			for _, e := range tblEdges {
				out = append(out, neighbor{id: e.Other, label: "changes entity state of", weight: 0.5})
			}
		}
	}
	return out, nil
}

type pqItem struct {
	score float64
	id    int64
}

type maxHeap []pqItem

func (h maxHeap) Len() int           { return len(h) }
func (h maxHeap) Less(i, j int) bool { return h[i].score > h[j].score }
func (h maxHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxHeap) Push(x any)        { *h = append(*h, x.(pqItem)) }
func (h *maxHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

type bestState struct {
	score    float64
	depth    int
	prev     int64
	hasPrev  bool
	label    string
	cochange int
	rerank   *float64
	final    float64
}

// Run executes best-first weighted graph expansion, pruning, co-change boost, reranking, and reporting.
func Run(ctx context.Context, cfg config.Settings, g *graph.Graph, seeds map[int64]Seed, opts Options) (map[string]any, error) {
	seedIDs := make([]int64, 0, len(seeds))
	for sid := range seeds {
		seedIDs = append(seedIDs, sid)
	}
	seedRows, err := g.Nodes(seedIDs)
	if err != nil {
		return nil, err
	}
	for sid, row := range seedRows {
		if ClassKinds[row.Kind] {
			edges, err := g.OutEdges(sid, "contains")
			if err != nil {
				return nil, err
			}
			for _, e := range edges {
				if _, exists := seeds[e.Other]; !exists {
					seeds[e.Other] = Seed{
						Score: seeds[sid].Score * 0.8,
						Why:   "member of changed " + Short(row),
					}
				}
			}
		}
	}

	best := make(map[int64]*bestState, len(seeds))
	var pq maxHeap
	for sid, s := range seeds {
		best[sid] = &bestState{score: s.Score, depth: 0, label: s.Why}
		pq = append(pq, pqItem{score: s.Score, id: sid})
	}
	heap.Init(&pq)

	expanded := make(map[int64]bool)
	cache := make(map[int64]graph.Node)
	var hubs []map[string]any
	prunedLow := 0

	for len(pq) > 0 && len(best) < opts.MaxNodes {
		it := heap.Pop(&pq).(pqItem)
		nid := it.id
		if expanded[nid] || it.score < best[nid].score-1e-9 {
			continue
		}
		expanded[nid] = true
		if best[nid].depth >= opts.MaxDepth {
			continue
		}
		n, ok := cache[nid]
		if !ok {
			loaded, err := g.NodeByID(nid)
			if err != nil || loaded == nil {
				continue
			}
			n = *loaded
			cache[nid] = n
		}
		neigh, err := Neighbors(g, n)
		if err != nil {
			return nil, err
		}
		if best[nid].label == "overrides" {
			filtered := neigh[:0]
			for _, x := range neigh {
				if x.label != "overridden by" {
					filtered = append(filtered, x)
				}
			}
			neigh = filtered
		}
		for _, lbl := range []string{"called by", "overridden by"} {
			var group []neighbor
			var rest []neighbor
			for _, x := range neigh {
				if x.label == lbl {
					group = append(group, x)
				} else {
					rest = append(rest, x)
				}
			}
			if len(group) > opts.HubThreshold {
				hubs = append(hubs, map[string]any{
					"symbol":   Short(n),
					"relation": lbl,
					"count":    len(group),
					"expanded": opts.HubKeep,
				})
				keep := min(opts.HubKeep, len(group))
				neigh = append(rest, group[:keep]...)
			}
		}
		for _, nb := range neigh {
			ns := best[nid].score * nb.weight
			if ns < opts.MinScore {
				prunedLow++
				continue
			}
			cur, exists := best[nb.id]
			if !exists || ns > cur.score+1e-9 {
				best[nb.id] = &bestState{
					score:   ns,
					depth:   best[nid].depth + 1,
					prev:    nid,
					hasPrev: true,
					label:   nb.label,
				}
				heap.Push(&pq, pqItem{score: ns, id: nb.id})
			}
		}
	}

	allIDs := make([]int64, 0, len(best))
	for id := range best {
		allIDs = append(allIDs, id)
	}
	rows, err := g.Nodes(allIDs)
	if err != nil {
		return nil, err
	}

	type repoPath struct{ repo, path string }
	seedFiles := make(map[repoPath]bool)
	for sid := range seeds {
		if r, ok := rows[sid]; ok && r.Path != "" {
			seedFiles[repoPath{r.Repo, r.Path}] = true
		}
	}

	ccBonus := make(map[repoPath]int)
	if opts.UseCochange && len(seedFiles) > 0 {
		for sf := range seedFiles {
			qRows, err := g.Query("SELECT b, n FROM cochange WHERE repo=? AND a=?", sf.repo, sf.path)
			if err != nil {
				continue
			}
			for qRows.Next() {
				var b string
				var cnt int
				if qRows.Scan(&b, &cnt) == nil {
					key := repoPath{sf.repo, b}
					if cnt > ccBonus[key] {
						ccBonus[key] = cnt
					}
				}
			}
			_ = qRows.Close()
		}
	}

	for nid, st := range best {
		r := rows[nid]
		cc := ccBonus[repoPath{r.Repo, r.Path}]
		st.cochange = cc
		bonus := 0.0
		if cc > 0 {
			bonus = min(0.15, 0.05*math.Log2(float64(1+cc)))
		}
		st.final = st.score + bonus
	}

	var cand []int64
	for nid := range best {
		if _, isSeed := seeds[nid]; !isSeed {
			cand = append(cand, nid)
		}
	}
	sort.Slice(cand, func(i, j int) bool {
		if best[cand[i]].final != best[cand[j]].final {
			return best[cand[i]].final > best[cand[j]].final
		}
		return cand[i] < cand[j]
	})

	rerankUsed := false
	if opts.Query != "" && opts.UseRerank && len(cand) > 0 {
		topN := min(80, len(cand))
		topIDs := cand[:topN]
		docs := make([]string, topN)
		for i, id := range topIDs {
			docs[i] = search.DocText(rows[id])
		}
		if rr, err := models.Rerank(ctx, cfg, opts.Query, docs); err == nil && len(rr) == topN {
			for i, s := range rr {
				val := math.Round(s*1000) / 1000
				best[topIDs[i]].rerank = &val
				best[topIDs[i]].final = 0.7*best[topIDs[i]].final + 0.3*s
			}
			rerankUsed = true
			sort.Slice(cand, func(i, j int) bool {
				if best[cand[i]].final != best[cand[j]].final {
					return best[cand[i]].final > best[cand[j]].final
				}
				return cand[i] < cand[j]
			})
		}
	}

	chain := func(nid int64) []string {
		var steps []string
		cur := nid
		has := true
		for has && best[cur].hasPrev {
			steps = append(steps, fmt.Sprintf("%s -> %s", best[cur].label, Short(rows[cur])))
			cur = best[cur].prev
		}
		for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
			steps[i], steps[j] = steps[j], steps[i]
		}
		return append([]string{Short(rows[cur])}, steps...)
	}

	topImpacted := cand
	if opts.TopK < len(topImpacted) {
		topImpacted = topImpacted[:opts.TopK]
	}
	impacted := make([]map[string]any, 0, len(topImpacted))
	for _, id := range topImpacted {
		r := rows[id]
		st := best[id]
		var loc any
		if r.Path != "" {
			loc = fmt.Sprintf("%s:%s:%d", r.Repo, r.Path, r.StartLine)
		}
		d := map[string]any{
			"symbol":   Short(r),
			"kind":     r.Kind,
			"qname":    r.QName,
			"location": loc,
			"score":    math.Round(st.final*1000) / 1000,
			"depth":    st.depth,
			"why":      chain(id),
		}
		if st.cochange > 0 {
			d["cochanged_commits"] = st.cochange
		}
		if st.rerank != nil {
			d["rerank"] = *st.rerank
		}
		impacted = append(impacted, d)
	}

	inGraphFiles := make(map[repoPath]bool)
	for id := range best {
		r := rows[id]
		inGraphFiles[repoPath{r.Repo, r.Path}] = true
	}
	type ccItem struct {
		rp repoPath
		n  int
	}
	var ccOnlyList []ccItem
	for rp, cnt := range ccBonus {
		if !inGraphFiles[rp] && cnt >= 3 {
			ccOnlyList = append(ccOnlyList, ccItem{rp, cnt})
		}
	}
	sort.Slice(ccOnlyList, func(i, j int) bool { return ccOnlyList[i].n > ccOnlyList[j].n })
	if len(ccOnlyList) > 10 {
		ccOnlyList = ccOnlyList[:10]
	}
	cochangeOnly := make([]map[string]any, 0, len(ccOnlyList))
	for _, x := range ccOnlyList {
		cochangeOnly = append(cochangeOnly, map[string]any{
			"file":              x.rp.repo + ":" + x.rp.path,
			"cochanged_commits": x.n,
		})
	}

	tableSet := make(map[string]bool)
	for _, id := range allIDs {
		if rows[id].Kind == "db_table" {
			tableSet[rows[id].Name] = true
		}
	}
	var tables []string
	for t := range tableSet {
		tables = append(tables, t)
	}
	sort.Strings(tables)

	classPairs := make(map[repoPath]bool)
	for sid := range seeds {
		if r, ok := rows[sid]; ok {
			addClassPair(classPairs, r)
		}
	}
	for _, id := range topImpacted {
		addClassPair(classPairs, rows[id])
	}

	tests := make([]map[string]any, 0)
	if len(classPairs) > 0 {
		var sortedPairs []repoPath
		for p := range classPairs {
			sortedPairs = append(sortedPairs, p)
		}
		sort.Slice(sortedPairs, func(i, j int) bool {
			if sortedPairs[i].repo != sortedPairs[j].repo {
				return sortedPairs[i].repo < sortedPairs[j].repo
			}
			return sortedPairs[i].path < sortedPairs[j].path
		})
		conds := make([]string, len(sortedPairs))
		args := make([]any, 0, len(sortedPairs)*2)
		for i, p := range sortedPairs {
			conds[i] = "(repo=? AND symbol=?)"
			args = append(args, p.repo, p.path)
		}
		tRows, err := g.Query(
			"SELECT repo, path, group_concat(symbol, ',') AS covers FROM tests WHERE "+strings.Join(conds, " OR ")+
				" GROUP BY repo, path ORDER BY count(*) DESC LIMIT 25",
			args...,
		)
		if err == nil {
			for tRows.Next() {
				var rRepo, rPath, rCov string
				if tRows.Scan(&rRepo, &rPath, &rCov) == nil {
					tests = append(tests, map[string]any{"repo": rRepo, "path": rPath, "covers": rCov})
				}
			}
			_ = tRows.Close()
		}
	}

	onto := make([]map[string]any, 0)
	if opts.WithOntology && len(tables) > 0 {
		dbName := "fineract_kr"
		if meta, err := g.Meta(); err == nil {
			if buildMap, ok := meta["build"].(map[string]any); ok {
				if od, ok := buildMap["ontology_db"].(string); ok && od != "" {
					dbName = od
				}
			}
		}
		oClient := ontology.NewClient(cfg)
		limit := min(15, len(tables))
		for _, tname := range tables[:limit] {
			res, err := oClient.Table(ctx, tname, dbName)
			if err != nil {
				onto = append(onto, map[string]any{"table": tname, "error": err.Error()})
				break
			}
			onto = append(onto, res)
		}
	}

	seedList := make([]map[string]any, 0, len(seeds))
	for sid, s := range seeds {
		r, ok := rows[sid]
		if !ok {
			continue
		}
		sr, hasSR := seedRows[sid]
		symRow := r
		if hasSR {
			symRow = sr
		}
		seedList = append(seedList, map[string]any{
			"symbol": Short(symRow),
			"qname":  r.QName,
			"why":    s.Why,
		})
		if len(seedList) >= 30 {
			break
		}
	}

	layerSpecs := []struct {
		key  string
		kind string
	}{
		{"api_endpoints", "endpoint"},
		{"ui_routes", "ui_route"},
		{"ui_screens", "ts_component"},
		{"db_tables", "db_table"},
	}
	summary := make(map[string][]string, len(layerSpecs))
	for _, ls := range layerSpecs {
		items := make([]string, 0)
		for _, id := range cand {
			if rows[id].Kind == ls.kind {
				items = append(items, Short(rows[id]))
				if len(items) >= 30 {
					break
				}
			}
		}
		summary[ls.key] = items
	}
	if hubs == nil {
		hubs = []map[string]any{}
	}
	if len(hubs) > 20 {
		hubs = hubs[:20]
	}

	return map[string]any{
		"seeds":               seedList,
		"impacted":            impacted,
		"summary":             summary,
		"tests":               tests,
		"ontology":            onto,
		"cochange_only_files": cochangeOnly,
		"pruning": map[string]any{
			"explored_nodes":   len(best),
			"returned":         len(impacted),
			"beyond_top_k":     max(0, len(cand)-opts.TopK),
			"cut_by_min_score": prunedLow,
			"hubs_truncated":   hubs,
			"rerank_used":      rerankUsed,
			"params": map[string]any{
				"max_depth":     opts.MaxDepth,
				"min_score":     opts.MinScore,
				"top_k":         opts.TopK,
				"hub_threshold": opts.HubThreshold,
				"hub_keep":      opts.HubKeep,
				"max_nodes":     opts.MaxNodes,
			},
		},
	}, nil
}

func addClassPair[T ~struct{ repo, path string }](m map[T]bool, r graph.Node) {
	if ClassKinds[r.Kind] {
		m[T{r.Repo, r.Name}] = true
	} else if CallableKinds[r.Kind] {
		sh := strings.ReplaceAll(Short(r), ".", "#")
		cls, _, _ := strings.Cut(sh, "#")
		m[T{r.Repo, cls}] = true
	}
}

// ImpactInput aggregates CLI or MCP inputs to impact_of.
type ImpactInput struct {
	Query   string
	Symbols []string
	Diff    string
	Commit  string
	Repo    string
	Options Options
}

// ImpactOf resolves seeds from commit/diff/symbols/query and runs graph impact propagation.
func ImpactOf(ctx context.Context, cfg config.Settings, g *graph.Graph, in ImpactInput) (map[string]any, error) {
	seeds := make(map[int64]Seed)
	info := make(map[string]any)

	if in.Commit != "" {
		scope, err := config.LoadScope(cfg)
		if err == nil {
			var repos []config.RepoScope
			if in.Repo != "" {
				if rs := scope.Repo(in.Repo); rs != nil {
					repos = []config.RepoScope{*rs}
				}
			} else {
				repos = scope.Repos
			}
			for _, rs := range repos {
				d, err := gitinfo.CommitDiff(rs.Root(), in.Commit)
				if err != nil {
					continue
				}
				ds, err := SeedsFromDiff(g, d, rs.Name)
				if err == nil {
					for k, v := range ds {
						seeds[k] = v
					}
				}
				info["commit_repo"] = rs.Name
				break
			}
		}
	}
	if in.Diff != "" {
		ds, err := SeedsFromDiff(g, in.Diff, in.Repo)
		if err != nil {
			return nil, err
		}
		for k, v := range ds {
			seeds[k] = v
		}
	}
	if len(in.Symbols) > 0 {
		ss, amb, err := SeedsFromSymbols(g, in.Symbols)
		if err != nil {
			return nil, err
		}
		for k, v := range ss {
			seeds[k] = v
		}
		if len(amb) > 0 {
			info["ambiguous_symbols"] = amb
		}
	}
	if in.Query != "" && len(seeds) == 0 {
		qs, qinfo, err := SeedsFromQuery(ctx, cfg, g, in.Query, 15)
		if err != nil {
			return nil, err
		}
		for k, v := range qs {
			seeds[k] = v
		}
		for k, v := range qinfo {
			info[k] = v
		}
	}
	if len(seeds) == 0 {
		out := map[string]any{"error": "시작점을 찾지 못함 (query/symbols/diff/commit 확인)"}
		for k, v := range info {
			out[k] = v
		}
		return out, nil
	}
	opts := in.Options
	opts.Query = in.Query
	res, err := Run(ctx, cfg, g, seeds, opts)
	if err != nil {
		return nil, err
	}
	res["input"] = info
	return res, nil
}

// Evaluate replays historical commits and computes recall@k, precision@k, and hit_rate@k.
func Evaluate(ctx context.Context, cfg config.Settings, g *graph.Graph, repo string, n int, since string, ks []int, log func(string)) (map[string]any, error) {
	if len(ks) == 0 {
		ks = []int{10, 20}
	}
	scope, err := config.LoadScope(cfg)
	if err != nil {
		return nil, err
	}
	rs := scope.Repo(repo)
	if rs == nil {
		return nil, fmt.Errorf("unknown repo: %s", repo)
	}
	known := make(map[string]bool)
	kRows, err := g.Query("SELECT DISTINCT path FROM nodes WHERE repo=?", repo)
	if err != nil {
		return nil, err
	}
	for kRows.Next() {
		var p string
		if kRows.Scan(&p) == nil {
			known[p] = true
		}
	}
	_ = kRows.Close()

	out, err := gitinfo.Git(rs.Root(), "log", "--since="+since, "--no-merges", "--format=@@%H", "--name-only")
	if err != nil {
		return nil, err
	}
	maxK := 0
	for _, k := range ks {
		if k > maxK {
			maxK = k
		}
	}

	var results []map[string]any
	for _, block := range strings.Split(out, "@@")[1:] {
		lines := strings.Split(block, "\n")
		if len(lines) == 0 {
			continue
		}
		sha := strings.TrimSpace(lines[0])
		var files []string
		for _, f := range lines[1:] {
			f = strings.TrimSpace(f)
			if known[f] {
				files = append(files, f)
			}
		}
		if len(files) < 2 || len(files) > 12 {
			continue
		}
		diff, err := gitinfo.CommitDiff(rs.Root(), sha)
		if err != nil {
			continue
		}
		perFile := make(map[string][]string)
		cur := ""
		for _, line := range strings.Split(diff, "\n") {
			if strings.HasPrefix(line, "+++ ") {
				cur = strings.TrimPrefix(strings.TrimSpace(line[4:]), "b/")
			} else if cur != "" && len(line) > 0 && (line[0] == '+' || line[0] == '-') && !strings.HasPrefix(line, "+++") && !strings.HasPrefix(line, "---") {
				perFile[cur] = append(perFile[cur], line[1:])
			}
		}
		seedFile := files[0]
		for _, f := range files[1:] {
			if len(perFile[f]) > len(perFile[seedFile]) {
				seedFile = f
			}
		}
		changed := strings.Join(perFile[seedFile], "\n")
		seeds := make(map[int64]Seed)
		mRows, err := g.Query("SELECT id, name FROM nodes WHERE repo=? AND path=? AND kind IN ('method','constructor')", repo, seedFile)
		if err == nil {
			for mRows.Next() {
				var mid int64
				var mname string
				if mRows.Scan(&mid, &mname) == nil {
					pat := regexp.MustCompile(`\b` + regexp.QuoteMeta(mname) + `\s*\(`)
					if pat.MatchString(changed) {
						seeds[mid] = Seed{Score: 1.0, Why: "changed"}
					}
				}
			}
			_ = mRows.Close()
		}
		if len(seeds) == 0 {
			continue
		}
		opts := DefaultOptions()
		opts.UseRerank = false
		opts.UseCochange = false
		opts.WithOntology = false
		opts.TopK = maxK * 4
		res, err := Run(ctx, cfg, g, seeds, opts)
		if err != nil {
			continue
		}
		var pred []string
		predSeen := make(map[string]bool)
		if impList, ok := res["impacted"].([]map[string]any); ok {
			for _, x := range impList {
				loc, _ := x["location"].(string)
				parts := strings.Split(loc, ":")
				if len(parts) >= 2 && parts[1] != seedFile && !predSeen[parts[1]] {
					predSeen[parts[1]] = true
					pred = append(pred, parts[1])
				}
			}
		}
		truth := make(map[string]bool)
		for _, f := range files {
			if f != seedFile {
				truth[f] = true
			}
		}
		parts := strings.Split(seedFile, "/")
		row := map[string]any{
			"sha":       sha[:min(9, len(sha))],
			"seed_file": parts[len(parts)-1],
			"seeds":     len(seeds),
			"truth":     len(truth),
		}
		for _, k := range ks {
			topP := pred
			if k < len(topP) {
				topP = topP[:k]
			}
			hit := 0
			for _, p := range topP {
				if truth[p] {
					hit++
				}
			}
			row[fmt.Sprintf("recall@%d", k)] = math.Round(float64(hit)/float64(len(truth))*1000) / 1000
			row[fmt.Sprintf("precision@%d", k)] = math.Round(float64(hit)/float64(max(1, min(k, len(pred))))*1000) / 1000
		}
		results = append(results, row)
		if log != nil {
			log(fmt.Sprintf("[eval] %v", row))
		}
		if len(results) >= n {
			break
		}
	}

	agg := map[string]any{"commits": len(results)}
	for _, k := range ks {
		for _, m := range []string{"recall", "precision"} {
			key := fmt.Sprintf("%s@%d", m, k)
			if len(results) == 0 {
				agg[key] = nil
				continue
			}
			sum := 0.0
			for _, r := range results {
				sum += r[key].(float64)
			}
			agg[key] = math.Round(sum/float64(len(results))*1000) / 1000
		}
		hrKey := fmt.Sprintf("hit_rate@%d", k)
		if len(results) == 0 {
			agg[hrKey] = nil
			continue
		}
		hits := 0
		rKey := fmt.Sprintf("recall@%d", k)
		for _, r := range results {
			if r[rKey].(float64) > 0 {
				hits++
			}
		}
		agg[hrKey] = math.Round(float64(hits)/float64(len(results))*1000) / 1000
	}
	return map[string]any{"aggregate": agg, "commits": results}, nil
}
