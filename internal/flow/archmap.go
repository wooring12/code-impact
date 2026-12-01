package flow

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	ciConfig "github.com/wooring12/code-impact/internal/config"
	"github.com/wooring12/code-impact/internal/graph"
	"github.com/wooring12/code-impact/internal/impact"
)

var (
	archLayers = []string{"화면 주소", "화면", "화면 서비스", "API", "핸들러", "서비스", "도메인·저장소", "DB"}
	edgeLabel  = map[string]string{
		"calls": "호출", "dispatches": "명령", "exposes": "API 공개", "http_calls": "HTTP",
		"reads_table": "조회", "writes_table": "기록", "maps_table": "매핑",
		"routes_to": "화면 연결", "resolves": "데이터 준비", "renders": "포함",
	}
	stateOrder  = map[string]int{"수정": 0, "예측": 1, "조회": 2, "연결": 3}
	compAssetRE = regexp.MustCompile(`^(.*\.component)\.(html|scss|css)$`)
)

const (
	maxPerLayer = 14
	maxContext  = 4
)

func openGraphRO() *graph.Graph {
	cfg := ciConfig.Load()
	g, err := graph.Open(cfg.DBPath, true)
	if err != nil {
		return nil
	}
	return g
}

func layerOfPath(repo, p string) int {
	name := filepath.Base(p)
	if repo == "web-app" {
		if strings.Contains(name, "routing") || strings.HasSuffix(name, ".routes.ts") {
			return 0
		}
		if strings.Contains(name, ".component.") || strings.Contains(p, "/translations/") ||
			strings.HasSuffix(name, ".html") || strings.HasSuffix(name, ".scss") || strings.HasSuffix(name, ".css") {
			return 1
		}
		return 2
	}
	low := strings.ToLower(p)
	if strings.Contains(low, "/db/changelog/") || strings.HasSuffix(name, ".sql") {
		return 7
	}
	if strings.Contains(p, "/api/") || strings.HasSuffix(name, "ApiResource.java") {
		return 3
	}
	if strings.Contains(p, "/handler/") || strings.HasSuffix(name, "CommandHandler.java") {
		return 4
	}
	if strings.Contains(p, "/service/") || strings.Contains(p, "/serialization/") || strings.Contains(p, "/data/") {
		return 5
	}
	if strings.Contains(p, "/domain/") || strings.Contains(name, "Repository") {
		return 6
	}
	return 5
}

func layerOfNode(n graph.Node) int {
	switch n.Kind {
	case "ui_route":
		return 0
	case "ts_component":
		return 1
	case "ts_service", "ts_resolver", "ts_class":
		return 2
	case "endpoint":
		return 3
	case "db_table":
		return 7
	}
	repo := n.Repo
	if repo == "" {
		repo = "fineract"
	}
	p := n.Path
	if p == "" {
		p = n.Name
	}
	return layerOfPath(repo, p)
}

type archBuilder struct {
	g     *graph.Graph
	nodes map[string]map[string]any
}

func newArchBuilder(g *graph.Graph) *archBuilder {
	return &archBuilder{g: g, nodes: make(map[string]map[string]any)}
}

func (a *archBuilder) add(key, label string, layer int, state string, extra map[string]any) map[string]any {
	n, ok := a.nodes[key]
	if !ok {
		n = map[string]any{
			"key":    key,
			"label":  label,
			"layer":  layer,
			"states": []string{},
		}
		for k, v := range extra {
			n[k] = v
		}
		a.nodes[key] = n
	}
	states := n["states"].([]string)
	has := false
	for _, s := range states {
		if s == state {
			has = true
			break
		}
	}
	if !has {
		n["states"] = append(states, state)
	}
	return n
}

func (a *archBuilder) owner(row graph.Node) graph.Node {
	for seen := 0; row.HasParent && seen < 5; seen++ {
		p, err := a.g.NodeByID(row.ParentID)
		if err != nil || p == nil {
			break
		}
		row = *p
	}
	return row
}

func (a *archBuilder) addGraphNode(row graph.Node, state string) map[string]any {
	if row.Kind != "endpoint" && row.Kind != "db_table" && row.Kind != "ui_route" {
		row = a.owner(row)
	}
	sub := row.Path
	switch row.Kind {
	case "endpoint":
		sub = "REST API"
	case "db_table":
		sub = "테이블"
	case "ui_route":
		sub = "화면 주소"
	}
	label := impact.Short(row)
	if row.Kind == "ui_route" {
		label = row.Name
	}
	return a.add(fmt.Sprintf("n:%d", row.ID), label, layerOfNode(row), state, map[string]any{
		"id":   row.ID,
		"kind": row.Kind,
		"repo": row.Repo,
		"path": row.Path,
		"sub":  sub,
	})
}

func (a *archBuilder) addFile(repo, p, state, modKind string) map[string]any {
	var row *graph.Node
	if a.g != nil {
		cands := []string{p}
		if m := compAssetRE.FindStringSubmatch(p); m != nil {
			cands = append(cands, m[1]+".ts")
		}
		var classKindList []string
		for k := range impact.ClassKinds {
			classKindList = append(classKindList, k)
		}
		phs := make([]string, len(classKindList))
		for i := range classKindList {
			phs[i] = "?"
		}
		for _, cand := range cands {
			args := []any{repo, cand}
			for _, k := range classKindList {
				args = append(args, k)
			}
			rows, err := a.g.QueryNodes(
				"SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra "+
					"FROM nodes WHERE repo=? AND path=? AND parent_id IS NULL AND kind IN ("+strings.Join(phs, ",")+") ORDER BY start_line LIMIT 1",
				args...,
			)
			if err == nil && len(rows) > 0 {
				row = &rows[0]
				break
			}
		}
	}
	var n map[string]any
	if row != nil {
		n = a.addGraphNode(*row, state)
	} else {
		n = a.add(fmt.Sprintf("f:%s:%s", repo, p), filepath.Base(p), layerOfPath(repo, p), state, map[string]any{
			"kind": "file",
			"repo": repo,
			"path": p,
			"sub":  p,
		})
	}
	files, _ := n["files"].([]string)
	has := false
	for _, f := range files {
		if f == p {
			has = true
			break
		}
	}
	if !has {
		n["files"] = append(files, p)
	}
	if modKind != "" && state == "수정" {
		n["mod_kind"] = modKind
	}
	return n
}

func (a *archBuilder) addQName(qname, state string) {
	if a.g == nil {
		return
	}
	rows, err := a.g.QueryNodes("SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE qname=?", qname)
	if err == nil && len(rows) > 0 {
		a.addGraphNode(rows[0], state)
	}
}

func (a *archBuilder) members(ids []int64) map[int64]int64 {
	member := make(map[int64]int64, len(ids))
	for _, id := range ids {
		member[id] = id
	}
	frontier := append([]int64(nil), ids...)
	for d := 0; d < 3 && len(frontier) > 0; d++ {
		var nxt []int64
		for i := 0; i < len(frontier); i += 400 {
			chunk := frontier[i:min(i+400, len(frontier))]
			phs := make([]string, len(chunk))
			args := make([]any, len(chunk))
			for j, id := range chunk {
				phs[j] = "?"
				args[j] = id
			}
			rows, err := a.g.Query("SELECT id, parent_id FROM nodes WHERE parent_id IN ("+strings.Join(phs, ",")+")", args...)
			if err != nil {
				continue
			}
			for rows.Next() {
				var cid, pid int64
				if rows.Scan(&cid, &pid) == nil {
					if _, exists := member[cid]; !exists {
						member[cid] = member[pid]
						nxt = append(nxt, cid)
					}
				}
			}
			_ = rows.Close()
		}
		frontier = nxt
	}
	return member
}

type rawEdge struct {
	src, dst int64
	kind     string
}

func (a *archBuilder) edgesFrom(ids []int64, kinds []string) []rawEdge {
	var out []rawEdge
	for i := 0; i < len(ids); i += 400 {
		chunk := ids[i:min(i+400, len(ids))]
		idPhs := make([]string, len(chunk))
		kPhs := make([]string, len(kinds))
		args := make([]any, 0, len(chunk)+len(kinds))
		for j, id := range chunk {
			idPhs[j] = "?"
			args = append(args, id)
		}
		for j, k := range kinds {
			kPhs[j] = "?"
			args = append(args, k)
		}
		rows, err := a.g.Query(
			"SELECT src, dst, kind FROM edges WHERE src IN ("+strings.Join(idPhs, ",")+") AND kind IN ("+strings.Join(kPhs, ",")+")",
			args...,
		)
		if err != nil {
			continue
		}
		for rows.Next() {
			var re rawEdge
			if rows.Scan(&re.src, &re.dst, &re.kind) == nil {
				out = append(out, re)
			}
		}
		_ = rows.Close()
	}
	return out
}

func (a *archBuilder) bridge(core []int64) {
	if len(core) < 2 {
		return
	}
	member := a.members(core)
	byOwner := make(map[int64][]int64)
	for nid, owner := range member {
		byOwner[owner] = append(byOwner[owner], nid)
	}
	step := func(nid int64) []int64 {
		var out []int64
		if es, err := a.g.OutEdges(nid, "calls", "dispatches", "http_calls", "routes_to", "renders"); err == nil {
			for _, e := range es {
				out = append(out, e.Other)
			}
		}
		if es, err := a.g.InEdges(nid, "exposes"); err == nil {
			for _, e := range es {
				out = append(out, e.Other)
			}
		}
		if es, err := a.g.InEdges(nid, "overrides"); err == nil {
			for i, e := range es {
				if i >= 8 {
					break
				}
				out = append(out, e.Other)
			}
		}
		if es, err := a.g.OutEdges(nid, "contains"); err == nil {
			for i, e := range es {
				if i >= 60 {
					break
				}
				out = append(out, e.Other)
			}
		}
		return out
	}

	for owner, sources := range byOwner {
		prev := make(map[int64]*int64)
		for _, s := range sources {
			prev[s] = nil
		}
		srcSet := make(map[int64]bool, len(sources))
		for _, s := range sources {
			srcSet[s] = true
		}
		frontier := append([]int64(nil), sources...)
		var found []int64
		for d := 0; d < 7; d++ {
			var nxt []int64
			for _, nid := range frontier {
				for _, other := range step(nid) {
					if _, seen := prev[other]; seen {
						continue
					}
					p := nid
					prev[other] = &p
					if otherOwner, ok := member[other]; ok && otherOwner != owner {
						found = append(found, other)
					} else {
						nxt = append(nxt, other)
					}
				}
			}
			if len(prev) > 4000 || len(nxt) == 0 {
				break
			}
			frontier = nxt
		}
		for i, target := range found {
			if i >= 12 {
				break
			}
			cur := prev[target]
			for cur != nil && !srcSet[*cur] {
				if row, err := a.g.NodeByID(*cur); err == nil && row != nil {
					a.addGraphNode(*row, "연결")
				}
				cur = prev[*cur]
			}
		}
	}
}

func (a *archBuilder) link() []map[string]any {
	if a.g == nil {
		return []map[string]any{}
	}
	var core []int64
	for _, n := range a.nodes {
		if id, ok := n["id"].(int64); ok {
			for _, st := range n["states"].([]string) {
				if st == "수정" || st == "예측" {
					core = append(core, id)
					break
				}
			}
		}
	}
	if len(core) > 0 {
		a.bridge(core)
		member := a.members(core)
		memberIDs := make([]int64, 0, len(member))
		for id := range member {
			memberIDs = append(memberIDs, id)
		}
		type ctxKey struct {
			owner int64
			kind  string
		}
		added := make(map[ctxKey]int)
		for _, e := range a.edgesFrom(memberIDs, []string{"exposes", "reads_table", "writes_table", "maps_table"}) {
			owner := member[e.src]
			k := ctxKey{owner, e.kind}
			if added[k] < maxContext {
				if row, err := a.g.NodeByID(e.dst); err == nil && row != nil {
					a.addGraphNode(*row, "연결")
					added[k]++
				}
			}
		}
		for i := 0; i < len(core); i += 400 {
			chunk := core[i:min(i+400, len(core))]
			phs := make([]string, len(chunk))
			args := make([]any, len(chunk))
			for j, id := range chunk {
				phs[j] = "?"
				args[j] = id
			}
			rows, err := a.g.Query("SELECT src, dst FROM edges WHERE kind='routes_to' AND dst IN ("+strings.Join(phs, ",")+")", args...)
			if err != nil {
				continue
			}
			for rows.Next() {
				var src, dst int64
				if rows.Scan(&src, &dst) == nil {
					k := ctxKey{dst, "route"}
					if added[k] < maxContext {
						if row, err := a.g.NodeByID(src); err == nil && row != nil {
							a.addGraphNode(*row, "연결")
							added[k]++
						}
					}
				}
			}
			_ = rows.Close()
		}
	}

	var ids []int64
	for _, n := range a.nodes {
		if id, ok := n["id"].(int64); ok {
			ids = append(ids, id)
		}
	}
	member := a.members(ids)
	memberIDs := make([]int64, 0, len(member))
	for id := range member {
		memberIDs = append(memberIDs, id)
	}
	var edgeKinds []string
	for k := range edgeLabel {
		edgeKinds = append(edgeKinds, k)
	}
	type edgeKey struct {
		a, b int64
		kind string
	}
	seen := make(map[edgeKey]bool)
	edges := make([]map[string]any, 0)
	for _, e := range a.edgesFrom(memberIDs, edgeKinds) {
		oa, okA := member[e.src]
		ob, okB := member[e.dst]
		if !okA || !okB || oa == ob {
			continue
		}
		ek := edgeKey{oa, ob, e.kind}
		if seen[ek] {
			continue
		}
		seen[ek] = true
		edges = append(edges, map[string]any{
			"from":  fmt.Sprintf("n:%d", oa),
			"to":    fmt.Sprintf("n:%d", ob),
			"kind":  e.kind,
			"label": edgeLabel[e.kind],
		})
	}
	return edges
}

// BuildArch produces the 8-layer architecture diagram payload from run state and diffs.
func BuildArch(predicted, modified []FileEntry, readQNames, readPaths []string, diffs map[string]string) map[string]any {
	g := openGraphRO()
	if g != nil {
		defer func() { _ = g.Close() }()
	}
	a := newArchBuilder(g)
	for _, f := range modified {
		a.addFile(f.Repo, f.Path, "수정", f.Kind)
	}
	for _, f := range predicted {
		a.addFile(f.Repo, f.Path, "예측", "")
	}
	for _, q := range readQNames {
		a.addQName(q, "조회")
	}
	for _, rp := range readPaths {
		repo, p, ok := strings.Cut(rp, "/")
		if ok && (repo == "web-app" || repo == "fineract") && p != "" {
			a.addFile(repo, p, "조회", "")
		}
	}
	edges := a.link()

	if g != nil && diffs != nil {
		for repo, text := range diffs {
			for p, ranges := range impact.ParseDiffOld(text) {
				if len(ranges) == 0 {
					continue
				}
				nodes, err := impact.ChangedSymbols(g, repo, p, ranges)
				if err != nil || len(nodes) == 0 {
					continue
				}
				syms := make([]string, len(nodes))
				for i, n := range nodes {
					syms[i] = impact.Short(n)
				}
				for _, n := range a.nodes {
					if n["repo"] == repo {
						if files, ok := n["files"].([]string); ok {
							for _, fn := range files {
								if fn == p {
									existing, _ := n["changed"].([]string)
									set := make(map[string]bool)
									for _, s := range existing {
										set[s] = true
									}
									for _, s := range syms {
										set[s] = true
									}
									var merged []string
									for s := range set {
										merged = append(merged, s)
									}
									sort.Strings(merged)
									if len(merged) > 12 {
										merged = merged[:12]
									}
									n["changed"] = merged
									break
								}
							}
						}
					}
				}
			}
		}
	}

	layers := make([]map[string]any, 0, len(archLayers))
	visible := make(map[string]bool)
	for i, name := range archLayers {
		var items []map[string]any
		for _, n := range a.nodes {
			if n["layer"] == i {
				sts := n["states"].([]string)
				sort.Slice(sts, func(x, y int) bool { return stateOrder[sts[x]] < stateOrder[sts[y]] })
				items = append(items, n)
			}
		}
		sort.Slice(items, func(x, y int) bool {
			sx := stateOrder[items[x]["states"].([]string)[0]]
			sy := stateOrder[items[y]["states"].([]string)[0]]
			if sx != sy {
				return sx < sy
			}
			return fmt.Sprint(items[x]["label"]) < fmt.Sprint(items[y]["label"])
		})
		shown := items
		if len(shown) > maxPerLayer {
			shown = shown[:maxPerLayer]
		}
		for _, n := range shown {
			visible[fmt.Sprint(n["key"])] = true
		}
		layers = append(layers, map[string]any{
			"name":  name,
			"nodes": shown,
			"more":  len(items) - len(shown),
		})
	}
	filteredEdges := make([]map[string]any, 0, len(edges))
	for _, e := range edges {
		if visible[fmt.Sprint(e["from"])] && visible[fmt.Sprint(e["to"])] {
			filteredEdges = append(filteredEdges, e)
		}
	}
	count := make(map[string]int, len(stateOrder))
	for s := range stateOrder {
		cnt := 0
		for _, n := range a.nodes {
			for _, st := range n["states"].([]string) {
				if st == s {
					cnt++
					break
				}
			}
		}
		count[s] = cnt
	}
	return map[string]any{
		"layers": layers,
		"edges":  filteredEdges,
		"count":  count,
		"graph":  g != nil,
	}
}
