package extract

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/wooring12/code-impact/internal/graph"
)

var (
	javaTypeDecls = map[string]string{
		"class":     "class",
		"interface": "interface",
		"enum":      "enum",
		"record":    "record",
	}
	javaHTTPVerbs = map[string]bool{"GET": true, "POST": true, "PUT": true, "DELETE": true, "PATCH": true, "HEAD": true}
	javaSQLHint   = regexp.MustCompile(`(?i)\b(select|insert|update|delete|from|join|where)\b`)
	javaTableRE   = regexp.MustCompile(`\b((?:m|acc|c|r|ref|job|x|stretchy|scheduled|batch|external|interop|request|sched)_[a-z0-9_]+)\b`)
	javaWriteRE   = regexp.MustCompile("(?i)\\b(?:insert\\s+into|update|delete\\s+from|merge\\s+into)\\s+[`\"]?([A-Za-z][A-Za-z0-9_]*)")
	javaRepoBases = map[string]bool{
		"JpaRepository": true, "CrudRepository": true, "PagingAndSortingRepository": true,
		"Repository": true, "JpaSpecificationExecutor": true, "ListCrudRepository": true,
	}
	javaWriteName = regexp.MustCompile(`^(save|delete|remove|update|insert|persist|merge|flush)`)
	javaReadName  = regexp.MustCompile(`^(find|get|exists|count|read|query|search|load|fetch|retrieve)`)
	javaAnnRE     = regexp.MustCompile(`@[\w.]+(\([^)]*\))?\s*`)
	javaGenRE     = regexp.MustCompile(`(?s)<.*>`)
	javaPathVarRE = regexp.MustCompile(`\{[^}]*\}`)
)

type annVal struct {
	kind string // "str", "ref", "raw"
	val  string
}

type jFile struct {
	rel      string
	src      []byte
	toks     []token
	comments []token
	pkg      string
	imports  map[string]string
}

type jParam struct {
	name      string
	typeText  string
	isVarargs bool
}

type jMethod struct {
	owner     *jType
	name      string
	params    []jParam
	ret       string
	ann       map[string]map[string]annVal
	isCtor    bool
	startTok  int
	bodyStart int // token index of '{', or -1 if abstract/interface method
	bodyEnd   int // token index of matching '}' (or ';' if bodyStart < 0)
	startLine int
	endLine   int
	id        int64
}

func (m *jMethod) qname() string {
	parts := make([]string, len(m.params))
	for i, p := range m.params {
		parts[i] = SimpleType(p.typeText)
	}
	return fmt.Sprintf("%s#%s(%s)", m.owner.qname, m.name, strings.Join(parts, ","))
}

type jType struct {
	name      string
	qname     string
	kind      string
	file      *jFile
	outer     *jType
	supersRaw []string
	supers    []*jType
	ann       map[string]map[string]annVal
	fields    map[string]string
	fieldList []string
	consts    map[string]string
	methods   []*jMethod
	startTok  int
	bodyStart int
	bodyEnd   int
	startLine int
	endLine   int
	id        int64
}

// SimpleType strips annotations, generic parameters, array markers, and package prefixes from a Java type.
func SimpleType(s string) string {
	s = javaAnnRE.ReplaceAllString(s, "")
	s = javaGenRE.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "[]", "")
	s = strings.ReplaceAll(s, "...", "")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, ".")
	last := parts[len(parts)-1]
	fields := strings.Fields(last)
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

func splitTop(s string) []string {
	var out []string
	depth := 0
	var cur strings.Builder
	for _, ch := range s {
		switch ch {
		case '<':
			depth++
		case '>':
			depth--
		}
		if ch == ',' && depth == 0 {
			out = append(out, cur.String())
			cur.Reset()
		} else {
			cur.WriteRune(ch)
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

func genericArgs(s string) []string {
	start := strings.IndexByte(s, '<')
	end := strings.LastIndexByte(s, '>')
	if start < 0 || end <= start {
		return nil
	}
	parts := splitTop(s[start+1 : end])
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

// JavaExtractor parses Java files with a pure-Go structural lexer/parser and emits graph nodes/edges.
type JavaExtractor struct {
	Repo       string
	Root       string
	Files      []string
	Types      map[string]*jType
	BySimple   map[string][]*jType
	Consts     map[string]string
	EntityTbl  map[string]string
	RepoEntity map[string]*jType
	BuilderCmd map[string][2]string
	Handlers   map[[2]string][]*jMethod
	Endpoints  []Endpoint
	tcache     map[string]*jType
	Stats      map[string]int
}

// NewJavaExtractor creates a pure-Go Java extractor for the specified repository files.
func NewJavaExtractor(repo, root string, files []string) *JavaExtractor {
	return &JavaExtractor{
		Repo:       repo,
		Root:       root,
		Files:      files,
		Types:      make(map[string]*jType),
		BySimple:   make(map[string][]*jType),
		Consts:     make(map[string]string),
		EntityTbl:  make(map[string]string),
		RepoEntity: make(map[string]*jType),
		BuilderCmd: make(map[string][2]string),
		Handlers:   make(map[[2]string][]*jMethod),
		tcache:     make(map[string]*jType),
		Stats: map[string]int{
			"files": 0, "types": 0, "methods": 0, "calls": 0,
			"dispatches": 0, "endpoints": 0, "tables": 0, "parse_errors": 0,
		},
	}
}

// Run executes parsing, type resolution, metadata extraction, and graph emission.
func (ex *JavaExtractor) Run(g *graph.Graph) (Result, error) {
	if err := ex.parseAll(); err != nil {
		return Result{}, err
	}
	for _, jt := range ex.Types {
		ctx := jt.outer
		if ctx == nil {
			ctx = jt
		}
		for _, raw := range jt.supersRaw {
			if sup := ex.resolveType(raw, jt.file, ctx); sup != nil && sup != jt {
				jt.supers = append(jt.supers, sup)
			}
		}
	}
	ex.collectMeta()
	if err := ex.emitNodes(g); err != nil {
		return Result{}, err
	}
	if err := ex.emitEdges(g); err != nil {
		return Result{}, err
	}
	classSet := make(map[string]struct{}, len(ex.BySimple))
	for name := range ex.BySimple {
		classSet[name] = struct{}{}
	}
	return Result{
		Stats:      ex.Stats,
		Endpoints:  ex.Endpoints,
		ClassNames: classSet,
	}, nil
}

func (ex *JavaExtractor) parseAll() error {
	for _, rel := range ex.Files {
		src, err := os.ReadFile(filepath.Join(ex.Root, rel))
		if err != nil {
			return err
		}
		toks, comments := tokenize(src, false)
		jf := &jFile{
			rel:      rel,
			src:      src,
			toks:     toks,
			comments: comments,
			imports:  make(map[string]string),
		}
		ex.parseFileTop(jf)
		ex.Stats["files"]++
	}
	return nil
}

func (ex *JavaExtractor) parseFileTop(jf *jFile) {
	toks := jf.toks
	i := 0
	for i < len(toks) {
		if toks[i].kind == tokIdent && toks[i].val == "package" {
			j := i + 1
			for j < len(toks) && toks[j].val != ";" {
				j++
			}
			jf.pkg = collapseWS(joinTokens(jf.src, toks, i+1, j))
			jf.pkg = strings.ReplaceAll(jf.pkg, " ", "")
			i = j + 1
			continue
		}
		if toks[i].kind == tokIdent && toks[i].val == "import" {
			j := i + 1
			isStatic := false
			if j < len(toks) && toks[j].val == "static" {
				isStatic = true
				j++
			}
			k := j
			for k < len(toks) && toks[k].val != ";" {
				k++
			}
			imp := strings.ReplaceAll(collapseWS(joinTokens(jf.src, toks, j, k)), " ", "")
			if !isStatic && !strings.HasSuffix(imp, ".*") && imp != "" {
				parts := strings.Split(imp, ".")
				jf.imports[parts[len(parts)-1]] = imp
			}
			i = k + 1
			continue
		}
		if toks[i].val == ";" {
			i++
			continue
		}
		nextIdx, parsed := ex.tryParseType(jf, i, nil)
		if parsed {
			i = nextIdx
			continue
		}
		i++
	}
}

func (ex *JavaExtractor) parseModifiersAndAnns(jf *jFile, idx int) (int, map[string]map[string]annVal, string) {
	toks := jf.toks
	anns := make(map[string]map[string]annVal)
	var mods []string
	i := idx
	for i < len(toks) {
		if toks[i].val == "@" {
			// Skip @interface declaration
			if i+1 < len(toks) && toks[i+1].val == "interface" {
				break
			}
			i++
			var nameParts []string
			for i < len(toks) && toks[i].kind == tokIdent {
				nameParts = append(nameParts, toks[i].val)
				i++
				if i < len(toks) && toks[i].val == "." {
					i++
					continue
				}
				break
			}
			annName := ""
			if len(nameParts) > 0 {
				annName = nameParts[len(nameParts)-1]
			}
			args := make(map[string]annVal)
			if i < len(toks) && toks[i].val == "(" {
				closeIdx := findMatching(toks, i, "(", ")")
				ex.parseAnnArgs(jf, i+1, closeIdx, args)
				i = closeIdx + 1
			}
			if annName != "" {
				anns[annName] = args
			}
			continue
		}
		if isJavaModifier(toks[i].val) {
			mods = append(mods, toks[i].val)
			i++
			continue
		}
		break
	}
	return i, anns, strings.Join(mods, " ")
}

func (ex *JavaExtractor) parseAnnArgs(jf *jFile, start, end int, out map[string]annVal) {
	toks := jf.toks
	i := start
	for i < end {
		// Split by top-level comma
		comma := i
		parenDepth, braceDepth := 0, 0
		for comma < end {
			v := toks[comma].val
			switch v {
			case "(":
				parenDepth++
			case ")":
				parenDepth--
			case "{":
				braceDepth++
			case "}":
				braceDepth--
			case ",":
				if parenDepth == 0 && braceDepth == 0 {
					goto foundArg
				}
			}
			comma++
		}
	foundArg:
		if comma > i {
			if comma-i >= 2 && toks[i].kind == tokIdent && toks[i+1].val == "=" {
				out[toks[i].val] = ex.parseLitOrRef(jf, i+2, comma)
			} else if _, exists := out["value"]; !exists {
				out["value"] = ex.parseLitOrRef(jf, i, comma)
			}
		}
		i = comma + 1
	}
}

func (ex *JavaExtractor) parseLitOrRef(jf *jFile, start, end int) annVal {
	toks := jf.toks
	if start >= end {
		return annVal{}
	}
	if toks[start].val == "{" {
		closeBrace := findMatching(toks, start, "{", "}")
		if closeBrace < end && closeBrace > start+1 {
			firstComma := start + 1
			for firstComma < closeBrace && toks[firstComma].val != "," {
				firstComma++
			}
			return ex.parseLitOrRef(jf, start+1, firstComma)
		}
	}
	if end-start == 1 && (toks[start].kind == tokString || toks[start].kind == tokTextBlock) {
		return annVal{kind: "str", val: unquoteString(toks[start])}
	}
	// Check binary string concatenation or multi-string
	hasPlus := false
	var sb strings.Builder
	allStrOrPlus := true
	isRef := true
	for k := start; k < end; k++ {
		if toks[k].kind == tokString || toks[k].kind == tokTextBlock {
			sb.WriteString(unquoteString(toks[k]))
			isRef = false
		} else if toks[k].val == "+" {
			hasPlus = true
			isRef = false
		} else {
			allStrOrPlus = false
			if toks[k].kind != tokIdent && toks[k].val != "." {
				isRef = false
			}
		}
	}
	if hasPlus && allStrOrPlus {
		return annVal{kind: "str", val: sb.String()}
	}
	if isRef {
		raw := strings.ReplaceAll(collapseWS(joinTokens(jf.src, toks, start, end)), " ", "")
		parts := strings.Split(raw, ".")
		return annVal{kind: "ref", val: parts[len(parts)-1]}
	}
	return annVal{kind: "raw", val: collapseWS(joinTokens(jf.src, toks, start, end))}
}

func isJavaModifier(s string) bool {
	switch s {
	case "public", "protected", "private", "static", "final", "abstract", "sealed", "non-sealed",
		"strictfp", "synchronized", "native", "transient", "volatile", "default":
		return true
	}
	return false
}

func (ex *JavaExtractor) tryParseType(jf *jFile, idx int, outer *jType) (int, bool) {
	toks := jf.toks
	cur, anns, _ := ex.parseModifiersAndAnns(jf, idx)
	if cur >= len(toks) {
		return idx, false
	}
	declKind, ok := javaTypeDecls[toks[cur].val]
	if !ok || cur+1 >= len(toks) || toks[cur+1].kind != tokIdent {
		return idx, false
	}
	name := toks[cur+1].val
	qname := name
	if outer != nil {
		qname = outer.qname + "." + name
	} else if jf.pkg != "" {
		qname = jf.pkg + "." + name
	}
	jt := &jType{
		name:      name,
		qname:     qname,
		kind:      declKind,
		file:      jf,
		outer:     outer,
		ann:       anns,
		fields:    make(map[string]string),
		consts:    make(map[string]string),
		startTok:  idx,
		startLine: toks[idx].startLine,
	}

	p := cur + 2
	if p < len(toks) && toks[p].val == "<" {
		p = skipAngle(toks, p)
	}
	if declKind == "record" && p < len(toks) && toks[p].val == "(" {
		closeParen := findMatching(toks, p, "(", ")")
		for _, param := range parseFormalParams(jf.src, toks[p+1:closeParen]) {
			jt.addField(param.name, param.typeText)
		}
		p = closeParen + 1
	}

	// Parse extends / implements / permits up to '{'
	bodyIdx := p
	for bodyIdx < len(toks) && toks[bodyIdx].val != "{" {
		if toks[bodyIdx].val == ";" {
			return bodyIdx + 1, true
		}
		bodyIdx++
	}
	if bodyIdx >= len(toks) {
		ex.Stats["parse_errors"]++
		return len(toks), true
	}
	jt.supersRaw = parseSupersList(jf.src, toks[p:bodyIdx])
	closeBrace := findMatching(toks, bodyIdx, "{", "}")
	jt.bodyStart = bodyIdx
	jt.bodyEnd = closeBrace
	jt.endLine = toks[closeBrace].endLine

	ex.Types[qname] = jt
	ex.BySimple[name] = append(ex.BySimple[name], jt)
	ex.parseTypeBody(jf, jt, bodyIdx+1, closeBrace)
	return closeBrace + 1, true
}

func (jt *jType) addField(name, typeText string) {
	if _, exists := jt.fields[name]; !exists {
		jt.fieldList = append(jt.fieldList, name)
	}
	jt.fields[name] = typeText
}

func parseSupersList(src []byte, toks []token) []string {
	var out []string
	i := 0
	for i < len(toks) {
		if toks[i].val == "extends" || toks[i].val == "implements" {
			i++
			for i < len(toks) && toks[i].val != "extends" && toks[i].val != "implements" && toks[i].val != "permits" {
				start := i
				angle := 0
				for i < len(toks) {
					v := toks[i].val
					if v == "<" {
						angle++
					} else if v == ">" {
						angle--
					} else if angle == 0 && (v == "," || v == "extends" || v == "implements" || v == "permits") {
						break
					}
					i++
				}
				raw := collapseWS(joinTokens(src, toks, start, i))
				if raw != "" {
					out = append(out, raw)
				}
				if i < len(toks) && toks[i].val == "," {
					i++
				}
			}
			continue
		}
		i++
	}
	return out
}

func (ex *JavaExtractor) parseTypeBody(jf *jFile, jt *jType, start, end int) {
	toks := jf.toks
	i := start
	// For enums, skip enum constant list up to ';' if present before members.
	if jt.kind == "enum" {
		pDepth, bDepth := 0, 0
		for i < end {
			v := toks[i].val
			switch v {
			case "(":
				pDepth++
			case ")":
				pDepth--
			case "{":
				bDepth++
			case "}":
				bDepth--
			case ";":
				if pDepth == 0 && bDepth == 0 {
					i++
					goto scanMembers
				}
			}
			if pDepth == 0 && bDepth == 0 && (isJavaModifier(v) || v == "@") {
				break
			}
			i++
		}
	}

scanMembers:
	for i < end {
		if toks[i].val == ";" {
			i++
			continue
		}
		// Static/instance initializer block
		if toks[i].val == "{" || (toks[i].val == "static" && i+1 < end && toks[i+1].val == "{") {
			bIdx := i
			if toks[i].val == "static" {
				bIdx = i + 1
			}
			cb := findMatching(toks, bIdx, "{", "}")
			i = cb + 1
			continue
		}

		// Nested type?
		nextIdx, isType := ex.tryParseType(jf, i, jt)
		if isType {
			i = nextIdx
			continue
		}

		memberStart := i
		cur, anns, modText := ex.parseModifiersAndAnns(jf, i)
		if cur >= end {
			break
		}
		// Skip generic type parameters on methods like `<T> T foo(...)`
		if toks[cur].val == "<" {
			cur = skipAngle(toks, cur)
		}

		// Scan statement/member header up to '(', ';', '=', or '{' at top level
		p := cur
		angle := 0
		foundParen := -1
		foundTerm := -1
		for p < end {
			v := toks[p].val
			if v == "<" {
				angle++
			} else if v == ">" && angle > 0 {
				angle--
			} else if angle == 0 {
				if v == "(" {
					foundParen = p
					break
				}
				if v == ";" || v == "=" || v == "{" {
					foundTerm = p
					break
				}
			}
			p++
		}

		if foundParen >= 0 {
			// Ensure this is a method or constructor declaration (identifier directly before '(')
			closeParen := findMatching(toks, foundParen, "(", ")")
			afterParen := closeParen + 1
			// Skip throws clause until '{' or ';'
			bodyIdx := -1
			semiIdx := -1
			for k := afterParen; k < end; k++ {
				if toks[k].val == "{" {
					bodyIdx = k
					break
				}
				if toks[k].val == ";" {
					semiIdx = k
					break
				}
			}
			if (bodyIdx >= 0 || semiIdx >= 0) && foundParen > cur {
				mname := toks[foundParen-1].val
				retType := strings.TrimSpace(joinTokens(jf.src, toks, cur, foundParen-1))
				isCtor := retType == "" && mname == jt.name
				params := parseFormalParams(jf.src, toks[foundParen+1:closeParen])
				var mBodyStart, mBodyEnd, mEndLine int
				if bodyIdx >= 0 {
					mBodyStart = bodyIdx
					mBodyEnd = findMatching(toks, bodyIdx, "{", "}")
					mEndLine = toks[mBodyEnd].endLine
					i = mBodyEnd + 1
				} else {
					mBodyStart = -1
					mBodyEnd = semiIdx
					mEndLine = toks[semiIdx].endLine
					i = semiIdx + 1
				}
				jt.methods = append(jt.methods, &jMethod{
					owner:     jt,
					name:      mname,
					params:    params,
					ret:       retType,
					ann:       anns,
					isCtor:    isCtor,
					startTok:  memberStart,
					bodyStart: mBodyStart,
					bodyEnd:   mBodyEnd,
					startLine: toks[memberStart].startLine,
					endLine:   mEndLine,
				})
				continue
			}
		}

		// Field or constant declaration
		if foundTerm >= 0 {
			// Find ending ';' respecting braces/parens
			stmtEnd := foundTerm
			pDepth, bDepth := 0, 0
			for stmtEnd < end {
				v := toks[stmtEnd].val
				switch v {
				case "(":
					pDepth++
				case ")":
					pDepth--
				case "{":
					bDepth++
				case "}":
					bDepth--
				case ";":
					if pDepth == 0 && bDepth == 0 {
						goto foundFieldEnd
					}
				}
				stmtEnd++
			}
		foundFieldEnd:
			ex.parseFieldStmt(jf, jt, cur, stmtEnd, modText)
			i = stmtEnd + 1
			continue
		}

		i++
	}
}

func (ex *JavaExtractor) parseFieldStmt(jf *jFile, jt *jType, start, end int, modText string) {
	toks := jf.toks
	if start >= end {
		return
	}
	// Split declarators on top-level ','
	var parts [][2]int
	pDepth, bDepth, aDepth := 0, 0, 0
	segStart := start
	for i := start; i < end; i++ {
		v := toks[i].val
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
			if pDepth == 0 && bDepth == 0 {
				aDepth++
			}
		case ">":
			if pDepth == 0 && bDepth == 0 && aDepth > 0 {
				aDepth--
			}
		case ",":
			if pDepth == 0 && bDepth == 0 && aDepth == 0 {
				parts = append(parts, [2]int{segStart, i})
				segStart = i + 1
			}
		}
	}
	if segStart < end {
		parts = append(parts, [2]int{segStart, end})
	}
	if len(parts) == 0 {
		return
	}

	// First declarator contains type + name [+ = val]
	first := parts[0]
	eqIdx := -1
	for i := first[0]; i < first[1]; i++ {
		if toks[i].val == "=" {
			eqIdx = i
			break
		}
	}
	nameIdx := first[1] - 1
	if eqIdx >= 0 {
		nameIdx = eqIdx - 1
	}
	// Strip trailing array brackets on variable name e.g. `int x[]`
	for nameIdx > first[0] && (toks[nameIdx].val == "]" || toks[nameIdx].val == "[") {
		nameIdx--
	}
	if nameIdx <= first[0] || toks[nameIdx].kind != tokIdent {
		return
	}
	ftype := strings.TrimSpace(joinTokens(jf.src, toks, first[0], nameIdx))
	isConst := strings.Contains(modText, "final") || jt.kind == "interface"

	for pi, seg := range parts {
		var fname string
		var valIdx int
		if pi == 0 {
			fname = toks[nameIdx].val
			if eqIdx >= 0 {
				valIdx = eqIdx + 1
			}
		} else {
			eq2 := -1
			for i := seg[0]; i < seg[1]; i++ {
				if toks[i].val == "=" {
					eq2 = i
					break
				}
			}
			nIdx := seg[1] - 1
			if eq2 >= 0 {
				nIdx = eq2 - 1
				valIdx = eq2 + 1
			}
			if nIdx >= seg[0] && toks[nIdx].kind == tokIdent {
				fname = toks[nIdx].val
			}
		}
		if fname == "" {
			continue
		}
		jt.addField(fname, ftype)
		if isConst && valIdx > 0 && valIdx < seg[1] && (toks[valIdx].kind == tokString || toks[valIdx].kind == tokTextBlock) {
			sval := unquoteString(toks[valIdx])
			jt.consts[fname] = sval
			if _, exists := ex.Consts[fname]; !exists {
				ex.Consts[fname] = sval
			}
		}
	}
}

func parseFormalParams(src []byte, toks []token) []jParam {
	if len(toks) == 0 {
		return nil
	}
	var out []jParam
	depth, angle, bDepth := 0, 0, 0
	segStart := 0
	addParam := func(s, e int) {
		if s >= e {
			return
		}
		// Skip leading annotations/modifiers
		i := s
		for i < e {
			if toks[i].val == "@" {
				i += 2
				if i < e && toks[i].val == "(" {
					i = findMatching(toks, i, "(", ")") + 1
				}
				continue
			}
			if toks[i].val == "final" {
				i++
				continue
			}
			break
		}
		if i >= e {
			return
		}
		// Last identifier (before optional []) is param name
		nameIdx := e - 1
		for nameIdx > i && (toks[nameIdx].val == "]" || toks[nameIdx].val == "[") {
			nameIdx--
		}
		if nameIdx <= i || toks[nameIdx].kind != tokIdent {
			return
		}
		isVarargs := false
		typeEnd := nameIdx
		for k := i; k < nameIdx; k++ {
			if toks[k].val == "..." {
				isVarargs = true
			}
		}
		out = append(out, jParam{
			name:      toks[nameIdx].val,
			typeText:  strings.TrimSpace(joinTokens(src, toks, i, typeEnd)),
			isVarargs: isVarargs,
		})
	}

	for i := 0; i < len(toks); i++ {
		v := toks[i].val
		switch v {
		case "(":
			depth++
		case ")":
			depth--
		case "{":
			bDepth++
		case "}":
			bDepth--
		case "<":
			if depth == 0 && bDepth == 0 {
				angle++
			}
		case ">":
			if depth == 0 && bDepth == 0 && angle > 0 {
				angle--
			}
		case ",":
			if depth == 0 && bDepth == 0 && angle == 0 {
				addParam(segStart, i)
				segStart = i + 1
			}
		}
	}
	if segStart < len(toks) {
		addParam(segStart, len(toks))
	}
	return out
}

func (ex *JavaExtractor) resolveType(text string, jf *jFile, ctx *jType) *jType {
	s := SimpleType(text)
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return nil
	}
	ctxQ := ""
	if ctx != nil {
		ctxQ = ctx.qname
	}
	cacheKey := jf.rel + "\x00" + ctxQ + "\x00" + s
	if cached, ok := ex.tcache[cacheKey]; ok {
		return cached
	}
	var res *jType
	for c := ctx; c != nil && res == nil; c = c.outer {
		res = ex.Types[c.qname+"."+s]
	}
	if res == nil {
		if imp, ok := jf.imports[s]; ok {
			res = ex.Types[imp]
			if res == nil {
				ex.tcache[cacheKey] = nil
				return nil
			}
		}
	}
	if res == nil && jf.pkg != "" {
		res = ex.Types[jf.pkg+"."+s]
	}
	if res == nil {
		full := strings.TrimSpace(javaGenRE.ReplaceAllString(text, ""))
		res = ex.Types[full]
	}
	if res == nil {
		cands := ex.BySimple[s]
		if len(cands) == 1 {
			res = cands[0]
		}
	}
	ex.tcache[cacheKey] = res
	return res
}

func (ex *JavaExtractor) ancestors(jt *jType) []*jType {
	var out []*jType
	seen := map[*jType]bool{jt: true}
	queue := append([]*jType(nil), jt.supers...)
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		queue = append(queue, s.supers...)
	}
	return out
}

func (ex *JavaExtractor) fieldType(jt *jType, name string) *jType {
	chain := append([]*jType{jt}, ex.ancestors(jt)...)
	for _, c := range chain {
		if ft, ok := c.fields[name]; ok {
			return ex.resolveType(ft, c.file, c)
		}
	}
	if jt.outer != nil {
		return ex.fieldType(jt.outer, name)
	}
	return nil
}

func (ex *JavaExtractor) findMethods(jt *jType, name string, nargs int) []*jMethod {
	chain := append([]*jType{jt}, ex.ancestors(jt)...)
	for _, c := range chain {
		var ms []*jMethod
		for _, m := range c.methods {
			if m.name == name && !m.isCtor {
				ms = append(ms, m)
			}
		}
		if len(ms) > 0 {
			var exact []*jMethod
			for _, m := range ms {
				if len(m.params) == nargs || (len(m.params) > 0 && m.params[len(m.params)-1].isVarargs && nargs >= len(m.params)-1) {
					exact = append(exact, m)
				}
			}
			if len(exact) > 0 {
				return exact
			}
			return ms
		}
	}
	return nil
}

func (ex *JavaExtractor) constValue(v annVal, jt *jType) string {
	switch v.kind {
	case "str":
		return v.val
	case "ref":
		if jt != nil {
			if s, ok := jt.consts[v.val]; ok {
				return s
			}
		}
		return ex.Consts[v.val]
	}
	return ""
}

func (ex *JavaExtractor) repoEntityOf(jt *jType) *jType {
	chain := append([]*jType{jt}, ex.ancestors(jt)...)
	for _, c := range chain {
		if ent, ok := ex.RepoEntity[c.qname]; ok {
			return ent
		}
	}
	return nil
}

func (ex *JavaExtractor) collectMeta() {
	for _, jt := range ex.Types {
		if _, hasEnt := jt.ann["Entity"]; hasEnt || jt.ann["Table"] != nil {
			tblAnn := jt.ann["Table"]
			v := tblAnn["name"]
			if v.kind == "" {
				v = tblAnn["value"]
			}
			if tbl := ex.constValue(v, jt); tbl != "" {
				ex.EntityTbl[jt.qname] = strings.ToLower(tbl)
			}
		}
		for _, raw := range jt.supersRaw {
			base := SimpleType(raw)
			args := genericArgs(raw)
			if len(args) > 0 && (javaRepoBases[base] || strings.HasSuffix(base, "Repository")) {
				if ent := ex.resolveType(args[0], jt.file, jt); ent != nil {
					ex.RepoEntity[jt.qname] = ent
				}
			}
		}
		if ct, ok := jt.ann["CommandType"]; ok {
			ent := ex.constValue(ct["entity"], jt)
			act := ex.constValue(ct["action"], jt)
			if ent != "" && act != "" {
				var pcs []*jMethod
				for _, m := range jt.methods {
					if m.name == "processCommand" {
						pcs = append(pcs, m)
					}
				}
				if len(pcs) == 0 {
					for _, m := range jt.methods {
						if !m.isCtor {
							pcs = append(pcs, m)
						}
					}
				}
				key := [2]string{ent, act}
				ex.Handlers[key] = append(ex.Handlers[key], pcs...)
			}
		}
	}

	for _, bt := range ex.BySimple["CommandWrapperBuilder"] {
		toks := bt.file.toks
		for _, m := range bt.methods {
			if m.bodyStart < 0 {
				continue
			}
			var ent, act string
			for k := m.bodyStart + 1; k < m.bodyEnd; k++ {
				if toks[k].val == "=" && k > m.bodyStart+1 && k+1 < m.bodyEnd {
					leftIdx := k - 1
					left := toks[leftIdx].val
					if leftIdx >= 2 && toks[leftIdx-1].val == "." && toks[leftIdx-2].val == "this" {
						// this.entityName = ...
					}
					valEnd := k + 1
					for valEnd < m.bodyEnd && toks[valEnd].val != ";" {
						valEnd++
					}
					val := ex.constValue(ex.parseLitOrRef(bt.file, k+1, valEnd), bt)
					if left == "entityName" && val != "" {
						ent = val
					} else if left == "actionName" && val != "" {
						act = val
					}
				}
			}
			if ent != "" && act != "" {
				ex.BuilderCmd[m.name] = [2]string{ent, act}
			}
		}
	}
}

func (ex *JavaExtractor) emitNodes(g *graph.Graph) error {
	for _, jt := range ex.Types {
		toks := jt.file.toks
		header := string(jfSlice(jt.file.src, toks[jt.startTok].start, toks[jt.bodyStart].start))
		var fieldsParts []string
		for _, fn := range jt.fieldList {
			fieldsParts = append(fieldsParts, SimpleType(jt.fields[fn])+" "+fn)
			if len(fieldsParts) >= 40 {
				break
			}
		}
		annNames := make([]string, 0, len(jt.ann))
		for k := range jt.ann {
			annNames = append(annNames, k)
		}
		sort.Strings(annNames)
		bodyText := ""
		if len(fieldsParts) > 0 {
			bodyText = "fields: " + strings.Join(fieldsParts, "; ")
		}
		id, err := g.AddNode(jt.kind, jt.name, jt.qname, graph.NodeInput{
			Repo:      ex.Repo,
			Path:      jt.file.rel,
			StartLine: jt.startLine,
			EndLine:   jt.endLine,
			Signature: truncateRunes(collapseWS(header), 500),
			Doc:       javadocBefore(jt.file.comments, jt.startLine),
			Body:      bodyText,
			Extra:     map[string]any{"annotations": annNames, "lang": "java"},
		})
		if err != nil {
			return err
		}
		jt.id = id
		ex.Stats["types"]++
	}

	for _, jt := range ex.Types {
		if jt.outer != nil {
			_ = g.AddEdge(jt.outer.id, jt.id, "contains", "")
			_ = g.UpdateParent(jt.id, jt.outer.id)
		}
		clsPath := ex.constValue(jt.ann["Path"]["value"], jt)
		toks := jt.file.toks
		for _, m := range jt.methods {
			sigEnd := toks[m.bodyEnd].end
			if m.bodyStart >= 0 {
				sigEnd = toks[m.bodyStart].start
			}
			sig := string(jfSlice(jt.file.src, toks[m.startTok].start, sigEnd))
			fullBody := string(jfSlice(jt.file.src, toks[m.startTok].start, toks[m.bodyEnd].end))
			kind := "method"
			if m.isCtor {
				kind = "constructor"
			}
			mid, err := g.AddNode(kind, m.name, m.qname(), graph.NodeInput{
				Repo:      ex.Repo,
				Path:      jt.file.rel,
				StartLine: m.startLine,
				EndLine:   m.endLine,
				Signature: truncateRunes(collapseWS(sig), 500),
				Doc:       javadocBefore(jt.file.comments, m.startLine),
				Body:      truncateRunes(fullBody, 6000),
				ParentID:  jt.id,
				Extra:     map[string]any{"lang": "java", "class": jt.name},
			})
			if err != nil {
				return err
			}
			m.id = mid
			_ = g.AddEdge(jt.id, mid, "contains", "")
			ex.Stats["methods"]++

			var verbs []string
			for v := range m.ann {
				if javaHTTPVerbs[v] {
					verbs = append(verbs, v)
				}
			}
			sort.Strings(verbs)
			if len(verbs) > 0 && (clsPath != "" || m.ann["Path"] != nil) {
				mpath := ex.constValue(m.ann["Path"]["value"], jt)
				var pathSegs []string
				for _, seg := range []string{clsPath, mpath} {
					seg = strings.Trim(seg, "/")
					if seg != "" {
						pathSegs = append(pathSegs, seg)
					}
				}
				epPath := "/" + strings.Join(pathSegs, "/")
				epPath = javaPathVarRE.ReplaceAllString(epPath, "{}")
				opSummary := ""
				if op, ok := m.ann["Operation"]; ok {
					opSummary = op["summary"].val
				}
				for _, verb := range verbs {
					ep := verb + " " + epPath
					eid, err := g.AddNode("endpoint", ep, "endpoint:"+ep, graph.NodeInput{
						Repo:      ex.Repo,
						Path:      jt.file.rel,
						StartLine: m.startLine,
						EndLine:   m.endLine,
						Signature: ep,
						Doc:       opSummary,
						Extra:     map[string]any{"verb": verb, "path": epPath},
					})
					if err != nil {
						return err
					}
					_ = g.AddEdge(m.id, eid, "exposes", "")
					ex.Endpoints = append(ex.Endpoints, Endpoint{ID: eid, Verb: verb, Path: epPath})
					ex.Stats["endpoints"]++
				}
			}
		}
	}
	return nil
}

func (ex *JavaExtractor) tableID(g *graph.Graph, name string) (int64, error) {
	lower := strings.ToLower(name)
	return g.AddNode("db_table", lower, "table:"+lower, graph.NodeInput{
		Signature: "DB table " + lower,
		Extra:     map[string]any{"table": lower},
	})
}

func (ex *JavaExtractor) emitEdges(g *graph.Graph) error {
	for _, jt := range ex.Types {
		for _, s := range jt.supers {
			_ = g.AddEdge(jt.id, s.id, "inherits", "")
		}
		for fname, ftype := range jt.fields {
			if ft := ex.resolveType(ftype, jt.file, jt); ft != nil && ft != jt {
				_ = g.AddEdge(jt.id, ft.id, "injects", fname)
			}
		}
		if ent, ok := ex.RepoEntity[jt.qname]; ok {
			_ = g.AddEdge(jt.id, ent.id, "repository_of", "")
		}
		if tbl, ok := ex.EntityTbl[jt.qname]; ok {
			tid, err := ex.tableID(g, tbl)
			if err != nil {
				return err
			}
			_ = g.AddEdge(jt.id, tid, "maps_table", "")
			ex.Stats["tables"]++
		}
		anc := ex.ancestors(jt)
		for _, m := range jt.methods {
			if !m.isCtor {
				for _, s := range anc {
					for _, sm := range s.methods {
						if sm.name == m.name && len(sm.params) == len(m.params) && !sm.isCtor {
							_ = g.AddEdge(m.id, sm.id, "overrides", "")
						}
					}
				}
			}
			if err := ex.analyzeMethod(g, m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (ex *JavaExtractor) analyzeMethod(g *graph.Graph, m *jMethod) error {
	if m.bodyStart < 0 {
		if m.owner.kind == "interface" {
			if repoEnt := ex.repoEntityOf(m.owner); repoEnt != nil {
				if _, ok := ex.EntityTbl[repoEnt.qname]; ok {
					ex.repoTableEdge(g, m.id, m.name, repoEnt)
				}
			}
		}
		if qv, ok := m.ann["Query"]["value"]; ok && qv.kind == "str" {
			ex.sqlEdges(g, m.id, []string{qv.val})
		}
		return nil
	}

	env := make(map[string]string, len(m.params)+8)
	for _, p := range m.params {
		env[p.name] = p.typeText
	}
	toks := m.owner.file.toks
	var literals []string

	// First pass: collect local variable types and string literals.
	for i := m.bodyStart + 1; i < m.bodyEnd; i++ {
		tok := toks[i]
		if tok.kind == tokString || tok.kind == tokTextBlock {
			literals = append(literals, unquoteString(tok))
			continue
		}
		if tok.val == "catch" && i+1 < m.bodyEnd && toks[i+1].val == "(" {
			cp := findMatching(toks, i+1, "(", ")")
			if cp > i+2 && toks[cp-1].kind == tokIdent {
				varName := toks[cp-1].val
				typePart := strings.TrimSpace(joinTokens(m.owner.file.src, toks, i+2, cp-1))
				firstType, _, _ := strings.Cut(typePart, "|")
				env[varName] = strings.TrimSpace(firstType)
			}
			continue
		}
		// Local var: `Type varName [= ...];` or `for (Type varName : ...)`
		if tok.kind == tokIdent && i+1 < m.bodyEnd && toks[i+1].kind == tokIdent {
			if looksLikeTypeDecl(toks, i, m.bodyEnd, env) {
				tyText, vName := extractLocalVar(m.owner.file.src, toks, i, m.bodyEnd)
				if tyText != "" && vName != "" {
					env[vName] = tyText
				}
			}
		}
	}

	// Second pass: invocations, object creations, method references.
	for i := m.bodyStart + 1; i < m.bodyEnd; i++ {
		tok := toks[i]
		// Method invocation: `ident(...)` (skip control keywords & `new Type(...)`)
		if tok.kind == tokIdent && i+1 < m.bodyEnd && toks[i+1].val == "(" {
			if isJavaKeywordCall(tok.val) || (i > m.bodyStart && toks[i-1].val == "new") {
				continue
			}
			closeParen := findMatching(toks, i+1, "(", ")")
			nargs := countCallArgs(toks[i+2 : closeParen])
			targets, recv := ex.resolveInvocation(m, env, i, nargs, 0)
			lineStr := fmt.Sprintf("%d", tok.startLine)
			for _, tm := range targets {
				_ = g.AddEdge(m.id, tm.id, "calls", lineStr)
				ex.Stats["calls"]++
				if tm.owner.name == "CommandWrapperBuilder" {
					if cmdPair, ok := ex.BuilderCmd[tm.name]; ok {
						for _, h := range ex.Handlers[cmdPair] {
							_ = g.AddEdge(m.id, h.id, "dispatches", cmdPair[0]+"/"+cmdPair[1])
							ex.Stats["dispatches"]++
						}
					}
				}
			}
			if recv != nil {
				if ent := ex.repoEntityOf(recv); ent != nil {
					allNoBody := true
					for _, x := range targets {
						if x.bodyStart >= 0 {
							allNoBody = false
							break
						}
					}
					if len(targets) == 0 || allNoBody {
						ex.repoTableEdge(g, m.id, tok.val, ent)
					}
				}
			}
			continue
		}

		// Object creation: `new Type<...>(...)`
		if tok.val == "new" && i+1 < m.bodyEnd {
			p := i + 1
			tStart := p
			for p < m.bodyEnd && (toks[p].kind == tokIdent || toks[p].val == ".") {
				p++
			}
			if p > tStart {
				typeName := strings.ReplaceAll(collapseWS(joinTokens(m.owner.file.src, toks, tStart, p)), " ", "")
				if p < m.bodyEnd && toks[p].val == "<" {
					p = skipAngle(toks, p)
				}
				if p < m.bodyEnd && toks[p].val == "(" {
					cp := findMatching(toks, p, "(", ")")
					nargs := countCallArgs(toks[p+1 : cp])
					if ct := ex.resolveType(typeName, m.owner.file, m.owner); ct != nil {
						var ctors, hit []*jMethod
						for _, cm := range ct.methods {
							if cm.isCtor {
								ctors = append(ctors, cm)
								if len(cm.params) == nargs {
									hit = append(hit, cm)
								}
							}
						}
						if len(hit) == 0 {
							hit = ctors
						}
						lineStr := fmt.Sprintf("%d", tok.startLine)
						for _, cm := range hit {
							_ = g.AddEdge(m.id, cm.id, "instantiates", lineStr)
						}
						if len(hit) == 0 {
							_ = g.AddEdge(m.id, ct.id, "instantiates", lineStr)
						}
					}
				}
			}
			continue
		}

		// Method reference: `expr::name`
		if tok.val == "::" && i > m.bodyStart && i+1 < m.bodyEnd && toks[i+1].kind == tokIdent {
			mname := toks[i+1].val
			objTok := toks[i-1]
			var targetType *jType
			if objTok.val == "this" {
				targetType = m.owner
			} else {
				targetType = ex.exprTypeBefore(m, env, i, 0)
				if targetType == nil {
					targetType = ex.resolveType(objTok.val, m.owner.file, m.owner)
				}
			}
			if targetType != nil {
				lineStr := fmt.Sprintf("%d", tok.startLine)
				for _, tm := range targetType.methods {
					if tm.name == mname {
						_ = g.AddEdge(m.id, tm.id, "calls", lineStr)
					}
				}
			}
		}
	}

	if len(literals) > 0 {
		ex.sqlEdges(g, m.id, literals)
	}
	return nil
}

func (ex *JavaExtractor) resolveInvocation(m *jMethod, env map[string]string, nameIdx, nargs, depth int) ([]*jMethod, *jType) {
	if depth > 12 {
		return nil, nil
	}
	toks := m.owner.file.toks
	name := toks[nameIdx].val
	// Check receiver before '.'
	if nameIdx == 0 || toks[nameIdx-1].val != "." {
		for c := m.owner; c != nil; c = c.outer {
			if found := ex.findMethods(c, name, nargs); len(found) > 0 {
				return found, c
			}
		}
		return nil, nil
	}
	dotIdx := nameIdx - 1
	if dotIdx > 0 && toks[dotIdx-1].val == "super" {
		for _, s := range m.owner.supers {
			if found := ex.findMethods(s, name, nargs); len(found) > 0 {
				return found, s
			}
		}
		return nil, nil
	}
	recvType := ex.exprTypeBefore(m, env, dotIdx, depth+1)
	if recvType == nil {
		return nil, nil
	}
	return ex.findMethods(recvType, name, nargs), recvType
}

func (ex *JavaExtractor) exprTypeBefore(m *jMethod, env map[string]string, endExclusive, depth int) *jType {
	if depth > 12 || endExclusive <= 0 {
		return nil
	}
	toks := m.owner.file.toks
	last := toks[endExclusive-1]
	if last.val == "this" {
		return m.owner
	}
	if last.val == ")" {
		// Find matching '(' backwards
		openParen := findMatchingBackwards(toks, endExclusive-1, "(", ")")
		if openParen < 0 {
			return nil
		}
		if openParen > 0 && toks[openParen-1].kind == tokIdent {
			// Method call or `new Type(...)`
			if openParen >= 2 && toks[openParen-2].val == "new" {
				return ex.resolveType(toks[openParen-1].val, m.owner.file, m.owner)
			}
			// Also handle `new Foo<Bar>(...)`
			if toks[openParen-1].val == ">" {
				// fallback: look back for `new`
			}
			nargs := countCallArgs(toks[openParen+1 : endExclusive-1])
			targets, _ := ex.resolveInvocation(m, env, openParen-1, nargs, depth+1)
			for _, x := range targets {
				if x.ret != "" {
					if r := ex.resolveType(x.ret, x.owner.file, x.owner); r != nil {
						return r
					}
				}
			}
			return nil
		}
		// Parenthesized expression
		return ex.exprTypeBefore(m, env, endExclusive-1, depth+1)
	}
	if last.kind == tokIdent {
		if endExclusive >= 2 && toks[endExclusive-2].val == "." {
			if endExclusive >= 3 && toks[endExclusive-3].val == "this" {
				return ex.fieldType(m.owner, last.val)
			}
			base := ex.exprTypeBefore(m, env, endExclusive-2, depth+1)
			if base == nil {
				// Could be qualified class name
				return ex.resolveType(last.val, m.owner.file, m.owner)
			}
			if ft := ex.fieldType(base, last.val); ft != nil {
				return ft
			}
			return ex.Types[base.qname+"."+last.val]
		}
		if ty, ok := env[last.val]; ok {
			return ex.resolveType(ty, m.owner.file, m.owner)
		}
		if ft := ex.fieldType(m.owner, last.val); ft != nil {
			return ft
		}
		if last.val[0] >= 'A' && last.val[0] <= 'Z' {
			return ex.resolveType(last.val, m.owner.file, m.owner)
		}
	}
	return nil
}

func (ex *JavaExtractor) repoTableEdge(g *graph.Graph, mid int64, name string, ent *jType) {
	tbl, ok := ex.EntityTbl[ent.qname]
	if !ok {
		return
	}
	tid, err := ex.tableID(g, tbl)
	if err != nil {
		return
	}
	if javaWriteName.MatchString(name) {
		_ = g.AddEdge(mid, tid, "writes_table", "repository."+name)
	} else if javaReadName.MatchString(name) {
		_ = g.AddEdge(mid, tid, "reads_table", "repository."+name)
	}
}

func (ex *JavaExtractor) sqlEdges(g *graph.Graph, mid int64, literals []string) {
	var hintLines []string
	for _, s := range literals {
		if javaSQLHint.MatchString(s) {
			hintLines = append(hintLines, s)
		}
	}
	if len(hintLines) == 0 {
		return
	}
	sql := strings.Join(hintLines, "\n")
	writes := make(map[string]bool)
	for _, m := range javaWriteRE.FindAllStringSubmatch(sql, -1) {
		w := strings.ToLower(m[1])
		if javaTableRE.MatchString(w) && javaTableRE.FindString(w) == w {
			writes[w] = true
		}
	}
	reads := make(map[string]bool)
	for _, r := range javaTableRE.FindAllString(strings.ToLower(sql), -1) {
		if !writes[r] {
			reads[r] = true
		}
	}
	for w := range writes {
		if tid, err := ex.tableID(g, w); err == nil {
			_ = g.AddEdge(mid, tid, "writes_table", "sql")
		}
	}
	for r := range reads {
		if tid, err := ex.tableID(g, r); err == nil {
			_ = g.AddEdge(mid, tid, "reads_table", "sql")
		}
	}
}

func findMatchingBackwards(toks []token, closeIdx int, open, close string) int {
	depth := 0
	for i := closeIdx; i >= 0; i-- {
		if toks[i].val == close {
			depth++
		} else if toks[i].val == open {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func countCallArgs(toks []token) int {
	if len(toks) == 0 {
		return 0
	}
	count := 1
	pDepth, bDepth, aDepth := 0, 0, 0
	for _, t := range toks {
		switch t.val {
		case "(":
			pDepth++
		case ")":
			pDepth--
		case "{":
			bDepth++
		case "}":
			bDepth--
		case "<":
			if pDepth == 0 && bDepth == 0 {
				aDepth++
			}
		case ">":
			if pDepth == 0 && bDepth == 0 && aDepth > 0 {
				aDepth--
			}
		case ",":
			if pDepth == 0 && bDepth == 0 && aDepth == 0 {
				count++
			}
		}
	}
	return count
}

func isJavaKeywordCall(name string) bool {
	switch name {
	case "if", "for", "while", "switch", "catch", "synchronized", "return", "throw", "super", "this", "assert":
		return true
	}
	return false
}

func looksLikeTypeDecl(toks []token, idx, limit int, _ map[string]string) bool {
	if idx > 0 {
		prev := toks[idx-1].val
		if prev != ";" && prev != "{" && prev != "}" && prev != "(" && prev != "final" {
			return false
		}
	}
	name := toks[idx].val
	if name == "return" || name == "throw" || name == "case" || name == "else" || name == "new" || name == "var" {
		return false
	}
	if len(name) > 0 && name[0] >= 'A' && name[0] <= 'Z' {
		return true
	}
	return false
}

func extractLocalVar(src []byte, toks []token, idx, limit int) (string, string) {
	p := idx
	for p < limit && (toks[p].kind == tokIdent || toks[p].val == ".") {
		p++
	}
	if p < limit && toks[p].val == "<" {
		p = skipAngle(toks, p)
	}
	for p+1 < limit && toks[p].val == "[" && toks[p+1].val == "]" {
		p += 2
	}
	if p >= limit || toks[p].kind != tokIdent {
		return "", ""
	}
	if p+1 < limit && (toks[p+1].val == "=" || toks[p+1].val == ";" || toks[p+1].val == ":" || toks[p+1].val == ",") {
		return strings.TrimSpace(joinTokens(src, toks, idx, p)), toks[p].val
	}
	return "", ""
}

func jfSlice(src []byte, start, end int) []byte {
	if start < 0 {
		start = 0
	}
	if end > len(src) {
		end = len(src)
	}
	if start >= end {
		return nil
	}
	return src[start:end]
}
