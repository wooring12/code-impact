package extract

import (
	"strings"

	"github.com/wooring12/code-impact/internal/graph"
)

// Endpoint represents a REST endpoint exposed by a Java controller method.
type Endpoint struct {
	ID   int64
	Verb string
	Path string
}

// HTTPCall represents an HTTP client call extracted from TypeScript code.
type HTTPCall struct {
	MethodID int64
	Verb     string
	URL      string
}

// Result summarizes extracted symbols, edges, and cross-language link inputs.
type Result struct {
	Stats      map[string]int
	Endpoints  []Endpoint
	HTTPCalls  []HTTPCall
	ClassNames map[string]struct{}
}

// Extractor defines the language extraction contract so pure-Go or external AST parsers can be swapped.
type Extractor interface {
	Run(g *graph.Graph) (Result, error)
}

// NormSegments normalizes an HTTP URL path into template-aware path segments.
func NormSegments(rawURL string) []string {
	pathOnly, _, _ := strings.Cut(rawURL, "?")
	parts := strings.Split(strings.TrimSpace(pathOnly), "/")
	segs := make([]string, 0, len(parts)+1)
	for _, s := range parts {
		if s == "" {
			continue
		}
		if strings.Contains(s, "{}") {
			segs = append(segs, "{}")
		} else {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 || (segs[0] != "v1" && segs[0] != "v2") {
		segs = append([]string{"v1"}, segs...)
	}
	return segs
}

// LinkHTTP matches TypeScript HttpClient calls against Java REST endpoints and emits http_calls edges.
func LinkHTTP(g *graph.Graph, calls []HTTPCall, endpoints []Endpoint) (map[string]int, error) {
	type parsedEp struct {
		id   int64
		verb string
		segs []string
	}
	eps := make([]parsedEp, 0, len(endpoints))
	for _, e := range endpoints {
		parts := strings.Split(e.Path, "/")
		var segs []string
		for _, p := range parts {
			if p != "" {
				segs = append(segs, p)
			}
		}
		eps = append(eps, parsedEp{id: e.ID, verb: e.Verb, segs: segs})
	}

	linked, unmatched := 0, 0
	for _, call := range calls {
		segs := NormSegments(call.URL)
		if len(segs) < 2 || segs[1] == "{}" {
			unmatched++
			continue
		}
		var best []int64
		bestScore := -1
		for _, ep := range eps {
			if ep.verb != call.Verb || len(ep.segs) != len(segs) {
				continue
			}
			ok := true
			score := 0
			for i := range segs {
				a, b := segs[i], ep.segs[i]
				if a == b {
					score++
				} else if a != "{}" && b != "{}" {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			if score > bestScore {
				best = []int64{ep.id}
				bestScore = score
			} else if score == bestScore {
				best = append(best, ep.id)
			}
		}
		for _, eid := range best {
			if err := g.AddEdge(call.MethodID, eid, "http_calls", call.Verb+" "+call.URL); err != nil {
				return nil, err
			}
		}
		if len(best) > 0 {
			linked++
		} else {
			unmatched++
		}
	}
	return map[string]int{"http_linked": linked, "http_unmatched": unmatched}, nil
}
