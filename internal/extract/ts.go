package extract

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/wooring12/code-impact/internal/graph"
)

var tsHTTPMethods = map[string]string{
	"get": "GET", "post": "POST", "put": "PUT", "delete": "DELETE", "patch": "PATCH",
}

var (
	tsTagRE     = regexp.MustCompile(`<([a-z][\w-]*)`)
	tsTmplSubRE = regexp.MustCompile(`\$\{[^}]*\}`)
	tsGenTypeRE = regexp.MustCompile(`(?s)<.*>`)
)

type tsClass struct {
	name        string
	rel         string
	kind        string
	selector    string
	templateURL string
	fields      map[string]string
	fieldList   []string
	consts      map[string]string
	methods     []*tsMethod
	startTok    int
	bodyStart   int
	bodyEnd     int
	startLine   int
	endLine     int
	id          int64
}

func (c *tsClass) qname() string {
	return fmt.Sprintf("ts:%s#%s", c.rel, c.name)
}

func (c *tsClass) addField(name, typeName string) {
	if _, ok := c.fields[name]; !ok {
		c.fieldList = append(c.fieldList, name)
	}
	c.fields[name] = typeName
}

type tsMethod struct {
	owner     *tsClass
	name      string
	startTok  int
	bodyStart int
	bodyEnd   int
	startLine int
	endLine   int
	id        int64
}

func (m *tsMethod) qname() string {
	return fmt.Sprintf("ts:%s#%s.%s", m.owner.rel, m.owner.name, m.name)
}

type tsFile struct {
	rel  string
	src  []byte
	toks []token
}

// TsTypeName normalizes TypeScript type annotations into their simple class/interface name.
func TsTypeName(s string) string {
	s = strings.TrimSpace(strings.TrimLeft(s, ":"))
	s = tsGenTypeRE.ReplaceAllString(s, "")
	first, _, _ := strings.Cut(s, "|")
	first = strings.TrimSpace(first)
	parts := strings.Split(first, ".")
	return parts[len(parts)-1]
}

// TsExtractor parses TypeScript/Angular files with a pure-Go structural lexer/parser.
type TsExtractor struct {
	Repo       string
	Root       string
	Files      []string
	Classes    map[string][]*tsClass
	HTTPCalls  []HTTPCall
	RouteFiles []*tsFile
	Stats      map[string]int
}

// NewTsExtractor constructs a pure-Go TypeScript/Angular extractor.
func NewTsExtractor(repo, root string, files []string) *TsExtractor {
	return &TsExtractor{
		Repo:    repo,
		Root:    root,
		Files:   files,
		Classes: make(map[string][]*tsClass),
		Stats: map[string]int{
			"files": 0, "classes": 0, "methods": 0, "calls": 0,
			"http_calls": 0, "routes": 0, "renders": 0, "parse_errors": 0,
		},
	}
}

// Run parses all TypeScript files and populates graph nodes and edges.
func (ex *TsExtractor) Run(g *graph.Graph) (Result, error) {
	for _, rel := range ex.Files {
		src, err := os.ReadFile(filepath.Join(ex.Root, rel))
		if err != nil {
			return Result{}, err
		}
		toks, _ := tokenize(src, true)
		tf := &tsFile{rel: rel, src: src, toks: toks}
		ex.Stats["files"]++
		ex.scanFile(tf)
		base := filepath.Base(rel)
		if strings.Contains(base, "routing") || strings.HasSuffix(rel, ".routes.ts") {
			ex.RouteFiles = append(ex.RouteFiles, tf)
		}
	}
	if err := ex.emit(g); err != nil {
		return Result{}, err
	}
	classSet := make(map[string]struct{}, len(ex.Classes))
	for name := range ex.Classes {
		classSet[name] = struct{}{}
	}
	return Result{
		Stats:      ex.Stats,
		HTTPCalls:  ex.HTTPCalls,
		ClassNames: classSet,
	}, nil
}

func (ex *TsExtractor) scanFile(tf *tsFile) {
	toks := tf.toks
	i := 0
	for i < len(toks) {
		if toks[i].kind == tokIdent && toks[i].val == "class" {
			// Check decorators/export/abstract preceding `class`
			declStart := i
			if i > 0 && toks[i-1].val == "abstract" {
				declStart = i - 1
			}
			kind, selector, tmpl, topStart := ex.parseDecoratorsBefore(tf, declStart)
			if i+1 < len(toks) && toks[i+1].kind == tokIdent {
				cname := toks[i+1].val
				if kind == "ts_class" && strings.HasSuffix(cname, "Resolver") {
					kind = "ts_resolver"
				}
				bodyIdx := i + 2
				for bodyIdx < len(toks) && toks[bodyIdx].val != "{" {
					bodyIdx++
				}
				if bodyIdx < len(toks) {
					closeBrace := findMatching(toks, bodyIdx, "{", "}")
					cls := &tsClass{
						name:        cname,
						rel:         tf.rel,
						kind:        kind,
						selector:    selector,
						templateURL: tmpl,
						fields:      make(map[string]string),
						consts:      make(map[string]string),
						startTok:    topStart,
						bodyStart:   bodyIdx,
						bodyEnd:     closeBrace,
						startLine:   toks[declStart].startLine,
						endLine:     toks[closeBrace].endLine,
					}
					ex.parseClassBody(tf, cls, bodyIdx+1, closeBrace)
					ex.Classes[cname] = append(ex.Classes[cname], cls)
					i = closeBrace + 1
					continue
				}
			}
		}
		i++
	}
}

func (ex *TsExtractor) parseDecoratorsBefore(tf *tsFile, declStart int) (kind, selector, tmpl string, topStart int) {
	toks := tf.toks
	kind = "ts_class"
	topStart = declStart
	// Walk backwards over `export`, `@Dec(...)`, or `@Dec`
	i := declStart - 1
	var decStarts []int
	for i >= 0 {
		if toks[i].val == "export" || toks[i].val == "default" {
			topStart = i
			i--
			continue
		}
		if toks[i].val == ")" {
			openP := findMatchingBackwards(toks, i, "(", ")")
			if openP > 1 && toks[openP-1].kind == tokIdent && toks[openP-2].val == "@" {
				decStarts = append(decStarts, openP-2)
				topStart = openP - 2
				i = openP - 3
				continue
			}
		}
		if i > 0 && toks[i].kind == tokIdent && toks[i-1].val == "@" {
			decStarts = append(decStarts, i-1)
			topStart = i - 1
			i -= 2
			continue
		}
		break
	}
	for _, ds := range decStarts {
		dname := toks[ds+1].val
		if dname == "Component" && ds+2 < len(toks) && toks[ds+2].val == "(" {
			kind = "ts_component"
			openObj := ds + 3
			if openObj < len(toks) && toks[openObj].val == "{" {
				closeObj := findMatching(toks, openObj, "{", "}")
				pairs := parseTSObjectPairs(toks, openObj, closeObj)
				if selRange, ok := pairs["selector"]; ok {
					selector = tsStrOf(toks, selRange[0])
				}
				if tmplRange, ok := pairs["templateUrl"]; ok {
					tmpl = tsStrOf(toks, tmplRange[0])
				}
			}
		} else if dname == "Injectable" {
			kind = "ts_service"
		}
	}
	return kind, selector, tmpl, topStart
}

func (ex *TsExtractor) parseClassBody(tf *tsFile, cls *tsClass, start, end int) {
	toks := tf.toks
	i := start
	for i < end {
		if toks[i].val == ";" {
			i++
			continue
		}
		// Skip decorators on fields/methods
		if toks[i].val == "@" && i+1 < end {
			i += 2
			if i < end && toks[i].val == "(" {
				i = findMatching(toks, i, "(", ")") + 1
			}
			continue
		}
		for i < end && isTSModifier(toks[i].val) {
			i++
		}
		if i >= end {
			break
		}
		// Method definition: `name(...) { ... }` (also `async name(...)` or `get/set name(...)`)
		if toks[i].kind == tokIdent && i+1 < end && toks[i+1].val == "(" {
			mname := toks[i].val
			closeParen := findMatching(toks, i+1, "(", ")")
			p := closeParen + 1
			if p < end && toks[p].val == ":" {
				p++
				for p < end && toks[p].val != "{" && toks[p].val != ";" {
					if toks[p].val == "<" {
						p = skipAngle(toks, p)
						continue
					}
					if toks[p].val == "(" {
						p = findMatching(toks, p, "(", ")") + 1
						continue
					}
					p++
				}
			}
			if p < end && toks[p].val == "{" {
				closeBody := findMatching(toks, p, "{", "}")
				if mname == "constructor" {
					ex.parseTSConstructorParams(tf, cls, i+2, closeParen)
				}
				cls.methods = append(cls.methods, &tsMethod{
					owner:     cls,
					name:      mname,
					startTok:  i,
					bodyStart: p,
					bodyEnd:   closeBody,
					startLine: toks[i].startLine,
					endLine:   toks[closeBody].endLine,
				})
				i = closeBody + 1
				continue
			}
		}

		// Field definition: `name[: Type] [= val];`
		if toks[i].kind == tokIdent {
			fname := toks[i].val
			p := i + 1
			if p < end && (toks[p].val == "!" || toks[p].val == "?") {
				p++
			}
			if p < end && toks[p].val == ":" {
				tStart := p + 1
				tEnd := tStart
				pDepth, bDepth, aDepth := 0, 0, 0
				for tEnd < end {
					v := toks[tEnd].val
					if v == "(" {
						pDepth++
					} else if v == ")" {
						pDepth--
					} else if v == "{" {
						bDepth++
					} else if v == "}" {
						bDepth--
					} else if v == "<" {
						aDepth++
					} else if v == ">" && aDepth > 0 {
						aDepth--
					} else if pDepth == 0 && bDepth == 0 && aDepth == 0 && (v == "=" || v == ";") {
						break
					}
					tEnd++
				}
				if tEnd > tStart {
					cls.addField(fname, TsTypeName(joinTokens(tf.src, toks, tStart, tEnd)))
				}
				p = tEnd
			}
			if p < end && toks[p].val == "=" {
				vStart := p + 1
				vEnd := vStart
				pDepth, bDepth := 0, 0
				for vEnd < end {
					v := toks[vEnd].val
					if v == "(" {
						pDepth++
					} else if v == ")" {
						pDepth--
					} else if v == "{" {
						bDepth++
					} else if v == "}" {
						bDepth--
					} else if pDepth == 0 && bDepth == 0 && v == ";" {
						break
					}
					vEnd++
				}
				if vStart < vEnd {
					if toks[vStart].kind == tokString || toks[vStart].kind == tokTemplate {
						if u, ok := ex.urlOf(tf, vStart, vEnd, 0, 0, cls, 0); ok {
							cls.consts[fname] = u
						}
					} else if toks[vStart].val == "inject" && vStart+2 < vEnd && toks[vStart+1].val == "(" {
						cp := findMatching(toks, vStart+1, "(", ")")
						if cp > vStart+2 {
							cls.addField(fname, TsTypeName(joinTokens(tf.src, toks, vStart+2, cp)))
						}
					}
				}
				i = vEnd + 1
				continue
			}
		}
		i++
	}
}

func (ex *TsExtractor) parseTSConstructorParams(tf *tsFile, cls *tsClass, start, end int) {
	toks := tf.toks
	i := start
	for i < end {
		// Split by top-level comma
		pDepth, bDepth, aDepth := 0, 0, 0
		comma := i
		for comma < end {
			v := toks[comma].val
			switch v {
			case "(":
				pDepth++
			case ")":
				pDepth--
			case "{":
				bDepth++
			case "}":
				bDepth--
			case "<":
				aDepth++
			case ">":
				if aDepth > 0 {
					aDepth--
				}
			case ",":
				if pDepth == 0 && bDepth == 0 && aDepth == 0 {
					goto gotParam
				}
			}
			comma++
		}
	gotParam:
		p := i
		if p < comma && toks[p].val == "@" {
			p += 2
			if p < comma && toks[p].val == "(" {
				p = findMatching(toks, p, "(", ")") + 1
			}
		}
		for p < comma && isTSModifier(toks[p].val) {
			p++
		}
		if p < comma && toks[p].kind == tokIdent {
			pname := toks[p].val
			colon := p + 1
			if colon < comma && toks[colon].val == "?" {
				colon++
			}
			if colon < comma && toks[colon].val == ":" {
				cls.addField(pname, TsTypeName(joinTokens(tf.src, toks, colon+1, comma)))
			}
		}
		i = comma + 1
	}
}

func isTSModifier(s string) bool {
	switch s {
	case "public", "private", "protected", "readonly", "static", "abstract", "override", "async", "declare":
		return true
	}
	return false
}

func (ex *TsExtractor) cls(name string) *tsClass {
	cands := ex.Classes[name]
	if len(cands) == 1 {
		return cands[0]
	}
	return nil
}

func (ex *TsExtractor) emit(g *graph.Graph) error {
	var all []*tsClass
	for _, list := range ex.Classes {
		all = append(all, list...)
	}
	for _, c := range all {
		tf := ex.findFile(c.rel)
		var header string
		if tf != nil {
			header = string(jfSlice(tf.src, tf.toks[c.startTok].start, tf.toks[c.bodyStart].start))
		}
		var fieldParts []string
		for _, fn := range c.fieldList {
			fieldParts = append(fieldParts, fn+":"+c.fields[fn])
		}
		doc := ""
		if c.selector != "" {
			doc = fmt.Sprintf("selector=%s template=%s", c.selector, c.templateURL)
		}
		id, err := g.AddNode(c.kind, c.name, c.qname(), graph.NodeInput{
			Repo:      ex.Repo,
			Path:      c.rel,
			StartLine: c.startLine,
			EndLine:   c.endLine,
			Signature: truncateRunes(collapseWS(header), 400),
			Doc:       doc,
			Body:      "fields: " + strings.Join(fieldParts, "; "),
			Extra:     map[string]any{"lang": "ts", "selector": c.selector, "templateUrl": c.templateURL},
		})
		if err != nil {
			return err
		}
		c.id = id
		ex.Stats["classes"]++

		for _, m := range c.methods {
			sig := ""
			bodyTxt := ""
			if tf != nil {
				sig = truncateRunes(collapseWS(string(jfSlice(tf.src, tf.toks[m.startTok].start, tf.toks[m.bodyStart].start))), 300)
				bodyTxt = truncateRunes(string(jfSlice(tf.src, tf.toks[m.startTok].start, tf.toks[m.bodyEnd].end)), 6000)
			}
			mid, err := g.AddNode("ts_method", m.name, m.qname(), graph.NodeInput{
				Repo:      ex.Repo,
				Path:      c.rel,
				StartLine: m.startLine,
				EndLine:   m.endLine,
				Signature: c.name + "." + sig,
				Body:      bodyTxt,
				ParentID:  c.id,
				Extra:     map[string]any{"lang": "ts", "class": c.name},
			})
			if err != nil {
				return err
			}
			m.id = mid
			_ = g.AddEdge(c.id, mid, "contains", "")
			ex.Stats["methods"]++
		}
	}

	for _, c := range all {
		tf := ex.findFile(c.rel)
		if tf == nil {
			continue
		}
		for _, m := range c.methods {
			ex.analyzeMethod(g, tf, c, m)
		}
	}
	ex.emitTemplates(g, all)
	ex.emitRoutes(g)
	return nil
}

func (ex *TsExtractor) findFile(rel string) *tsFile {
	for _, rf := range ex.RouteFiles {
		if rf.rel == rel {
			return rf
		}
	}
	// Re-read only if not in RouteFiles; actually cache? Let's just tokenize file quickly or keep map.
	src, err := os.ReadFile(filepath.Join(ex.Root, rel))
	if err != nil {
		return nil
	}
	toks, _ := tokenize(src, true)
	return &tsFile{rel: rel, src: src, toks: toks}
}

func (ex *TsExtractor) analyzeMethod(g *graph.Graph, tf *tsFile, c *tsClass, m *tsMethod) {
	toks := tf.toks
	for i := m.bodyStart + 1; i < m.bodyEnd; i++ {
		if toks[i].kind != tokIdent || i+1 >= m.bodyEnd || toks[i+1].val != "(" {
			continue
		}
		if i < 2 || toks[i-1].val != "." {
			continue
		}
		prop := toks[i].val
		lineStr := fmt.Sprintf("%d", toks[i].startLine)
		if toks[i-2].val == "this" {
			for _, tm := range c.methods {
				if tm.name == prop {
					_ = g.AddEdge(m.id, tm.id, "calls", lineStr)
					ex.Stats["calls"]++
				}
			}
			continue
		}
		if i >= 4 && toks[i-2].kind == tokIdent && toks[i-3].val == "." && toks[i-4].val == "this" {
			fname := toks[i-2].val
			ftype := c.fields[fname]
			if (ftype == "HttpClient" || fname == "http") && tsHTTPMethods[prop] != "" {
				cp := findMatching(toks, i+1, "(", ")")
				argStart := i + 2
				argEnd := firstArgEnd(toks, argStart, cp)
				if u, ok := ex.urlOf(tf, argStart, argEnd, m.bodyStart, m.bodyEnd, c, 0); ok && u != "" {
					ex.HTTPCalls = append(ex.HTTPCalls, HTTPCall{MethodID: m.id, Verb: tsHTTPMethods[prop], URL: u})
					ex.Stats["http_calls"]++
				}
				continue
			}
			if target := ex.cls(ftype); target != nil {
				for _, tm := range target.methods {
					if tm.name == prop {
						_ = g.AddEdge(m.id, tm.id, "calls", lineStr)
						ex.Stats["calls"]++
					}
				}
			}
		}
	}
}

func firstArgEnd(toks []token, start, closeParen int) int {
	pDepth, bDepth, sDepth := 0, 0, 0
	for i := start; i < closeParen; i++ {
		switch toks[i].val {
		case "(":
			pDepth++
		case ")":
			pDepth--
		case "{":
			bDepth++
		case "}":
			bDepth--
		case "[":
			sDepth++
		case "]":
			sDepth--
		case ",":
			if pDepth == 0 && bDepth == 0 && sDepth == 0 {
				return i
			}
		}
	}
	return closeParen
}

func (ex *TsExtractor) urlOf(tf *tsFile, start, end, bodyStart, bodyEnd int, c *tsClass, depth int) (string, bool) {
	if start >= end || depth > 4 {
		return "", false
	}
	toks := tf.toks
	// Handle `+` binary concatenation at top level
	pDepth, bDepth := 0, 0
	for i := start; i < end; i++ {
		switch toks[i].val {
		case "(":
			pDepth++
		case ")":
			pDepth--
		case "{":
			bDepth++
		case "}":
			bDepth--
		case "+":
			if pDepth == 0 && bDepth == 0 {
				l, lok := ex.urlOf(tf, start, i, bodyStart, bodyEnd, c, depth+1)
				r, rok := ex.urlOf(tf, i+1, end, bodyStart, bodyEnd, c, depth+1)
				if !lok && !rok {
					return "", false
				}
				if !lok {
					l = "{}"
				}
				if !rok {
					r = "{}"
				}
				return l + r, true
			}
		}
	}
	if end-start == 1 {
		tok := toks[start]
		if tok.kind == tokString {
			return unquoteString(tok), true
		}
		if tok.kind == tokTemplate {
			raw := unquoteString(tok)
			resolved := tsTmplSubRE.ReplaceAllStringFunc(raw, func(sub string) string {
				inner := strings.TrimSpace(sub[2 : len(sub)-1])
				if inner == "" {
					return "{}"
				}
				subToks, _ := tokenize([]byte(inner), true)
				if len(subToks) == 0 {
					return "{}"
				}
				subTF := &tsFile{src: []byte(inner), toks: subToks}
				if val, ok := ex.urlOf(subTF, 0, len(subToks), 0, 0, c, depth+1); ok {
					return val
				}
				// Check local var in original body
				if len(subToks) == 1 && subToks[0].kind == tokIdent && bodyEnd > bodyStart {
					if val, ok := ex.resolveLocalVar(tf, subToks[0].val, bodyStart, bodyEnd, c, depth+1); ok {
						return val
					}
				}
				return "{}"
			})
			return resolved, true
		}
		if tok.kind == tokIdent && bodyEnd > bodyStart {
			return ex.resolveLocalVar(tf, tok.val, bodyStart, bodyEnd, c, depth+1)
		}
	}
	if end-start == 3 && toks[start].val == "this" && toks[start+1].val == "." && toks[start+2].kind == tokIdent && c != nil {
		val, ok := c.consts[toks[start+2].val]
		return val, ok
	}
	return "", false
}

func (ex *TsExtractor) resolveLocalVar(tf *tsFile, name string, bodyStart, bodyEnd int, c *tsClass, depth int) (string, bool) {
	toks := tf.toks
	for i := bodyStart + 1; i+2 < bodyEnd; i++ {
		if toks[i].kind == tokIdent && toks[i].val == name && toks[i+1].val == "=" {
			if i > bodyStart && (toks[i-1].val == "const" || toks[i-1].val == "let" || toks[i-1].val == "var") {
				vEnd := i + 2
				for vEnd < bodyEnd && toks[vEnd].val != ";" && toks[vEnd].startLine == toks[i].startLine {
					vEnd++
				}
				return ex.urlOf(tf, i+2, vEnd, bodyStart, bodyEnd, c, depth+1)
			}
		}
	}
	return "", false
}

func (ex *TsExtractor) emitTemplates(g *graph.Graph, all []*tsClass) {
	bySelector := make(map[string]*tsClass)
	for _, c := range all {
		if c.selector != "" {
			bySelector[c.selector] = c
		}
	}
	for _, c := range all {
		if c.templateURL == "" {
			continue
		}
		p := filepath.Clean(filepath.Join(ex.Root, filepath.Dir(c.rel), c.templateURL))
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		seen := make(map[string]bool)
		for _, m := range tsTagRE.FindAllStringSubmatch(string(data), -1) {
			tag := m[1]
			if seen[tag] {
				continue
			}
			seen[tag] = true
			if child, ok := bySelector[tag]; ok && child != c {
				_ = g.AddEdge(c.id, child.id, "renders", tag)
				ex.Stats["renders"]++
			}
		}
	}
}

func (ex *TsExtractor) emitRoutes(g *graph.Graph) {
	for _, rf := range ex.RouteFiles {
		ex.walkRouteObjects(g, rf, 0, len(rf.toks)-1, nil)
	}
}

func (ex *TsExtractor) walkRouteObjects(g *graph.Graph, rf *tsFile, start, end int, parentSegs []string) {
	toks := rf.toks
	for i := start; i <= end; i++ {
		if toks[i].val != "{" {
			continue
		}
		closeObj := findMatching(toks, i, "{", "}")
		if closeObj > end {
			break
		}
		pairs := parseTSObjectPairs(toks, i, closeObj)
		if pathSpan, hasPath := pairs["path"]; hasPath {
			pStr := tsStrOf(toks, pathSpan[0])
			if pStr != "" || toks[pathSpan[0]].kind == tokString {
				segs := append([]string(nil), parentSegs...)
				if pStr != "" {
					segs = append(segs, pStr)
				}
				full := "/" + strings.Join(segs, "/")
				compSpan, hasComp := pairs["component"]
				var resolvePairs map[string][2]int
				if resSpan, hasRes := pairs["resolve"]; hasRes && toks[resSpan[0]].val == "{" {
					rc := findMatching(toks, resSpan[0], "{", "}")
					resolvePairs = parseTSObjectPairs(toks, resSpan[0], rc)
				}
				if hasComp || len(resolvePairs) > 0 {
					rid, err := g.AddNode("ui_route", full, fmt.Sprintf("route:%s:%s", rf.rel, full), graph.NodeInput{
						Repo:      ex.Repo,
						Path:      rf.rel,
						StartLine: toks[i].startLine,
						EndLine:   toks[closeObj].endLine,
						Signature: fmt.Sprintf("UI route %s (%s)", full, filepath.Dir(rf.rel)),
						Extra:     map[string]any{"lang": "ts", "module": filepath.Dir(rf.rel)},
					})
					if err == nil {
						ex.Stats["routes"]++
						if hasComp && compSpan[0] < compSpan[1] {
							if cc := ex.cls(toks[compSpan[0]].val); cc != nil {
								_ = g.AddEdge(rid, cc.id, "routes_to", "")
							}
						}
						for _, rv := range resolvePairs {
							if rv[0] < rv[1] {
								if rc := ex.cls(toks[rv[0]].val); rc != nil {
									_ = g.AddEdge(rid, rc.id, "resolves", "")
								}
							}
						}
					}
				}
				if childSpan, hasChildren := pairs["children"]; hasChildren {
					ex.walkRouteObjects(g, rf, childSpan[0], childSpan[1]-1, segs)
				}
				i = closeObj
				continue
			}
		}
		// Not a route object, recurse inside it
		ex.walkRouteObjects(g, rf, i+1, closeObj-1, parentSegs)
		i = closeObj
	}
}

func parseTSObjectPairs(toks []token, openIdx, closeIdx int) map[string][2]int {
	out := make(map[string][2]int)
	if openIdx >= closeIdx || toks[openIdx].val != "{" {
		return out
	}
	i := openIdx + 1
	for i < closeIdx {
		pDepth, bDepth, sDepth := 0, 0, 0
		comma := i
		for comma < closeIdx {
			switch toks[comma].val {
			case "(":
				pDepth++
			case ")":
				pDepth--
			case "{":
				bDepth++
			case "}":
				bDepth--
			case "[":
				sDepth++
			case "]":
				sDepth--
			case ",":
				if pDepth == 0 && bDepth == 0 && sDepth == 0 {
					goto gotPair
				}
			}
			comma++
		}
	gotPair:
		if comma > i+2 && toks[i+1].val == ":" {
			key := strings.Trim(toks[i].val, "'\"")
			out[key] = [2]int{i + 2, comma}
		}
		i = comma + 1
	}
	return out
}

func tsStrOf(toks []token, idx int) string {
	if idx < 0 || idx >= len(toks) {
		return ""
	}
	tok := toks[idx]
	if tok.kind == tokString {
		return unquoteString(tok)
	}
	if tok.kind == tokTemplate {
		return tsTmplSubRE.ReplaceAllString(unquoteString(tok), "{}")
	}
	return ""
}
