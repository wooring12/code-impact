package extract

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokKind uint8

const (
	tokIdent tokKind = iota
	tokNumber
	tokString
	tokTextBlock
	tokTemplate
	tokChar
	tokPunct
	tokComment
)

type token struct {
	kind      tokKind
	val       string
	start     int
	end       int
	startLine int
	endLine   int
}

var wsCollapseRE = regexp.MustCompile(`\s+`)

func collapseWS(s string) string {
	return strings.TrimSpace(wsCollapseRE.ReplaceAllString(s, " "))
}

func truncateRunes(s string, maxRunes int) string {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// tokenize scans Java or TypeScript source bytes into code tokens and comments with 1-based line numbers.
func tokenize(src []byte, isTS bool) ([]token, []token) {
	var code, comments []token
	line := 1
	n := len(src)
	i := 0

	advance := func(to int) {
		for j := i; j < to; j++ {
			if src[j] == '\n' {
				line++
			}
		}
		i = to
	}

	for i < n {
		b := src[i]
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' {
			if b == '\n' {
				line++
			}
			i++
			continue
		}

		// Line comment
		if b == '/' && i+1 < n && src[i+1] == '/' {
			start, sl := i, line
			j := i + 2
			for j < n && src[j] != '\n' {
				j++
			}
			comments = append(comments, token{kind: tokComment, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: sl})
			advance(j)
			continue
		}

		// Block comment
		if b == '/' && i+1 < n && src[i+1] == '*' {
			start, sl := i, line
			j := i + 2
			for j+1 < n && !(src[j] == '*' && src[j+1] == '/') {
				j++
			}
			if j+1 < n {
				j += 2
			} else {
				j = n
			}
			advance(j)
			comments = append(comments, token{kind: tokComment, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: line})
			continue
		}

		// Java text block """..."""
		if !isTS && b == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			start, sl := i, line
			j := i + 3
			for j+2 < n {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == '"' && src[j+1] == '"' && src[j+2] == '"' {
					j += 3
					break
				}
				j++
			}
			if j > n {
				j = n
			}
			advance(j)
			code = append(code, token{kind: tokTextBlock, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: line})
			continue
		}

		// String literals "..." or '...'
		if b == '"' || (isTS && b == '\'') {
			start, sl, quote := i, line, b
			j := i + 1
			for j < n {
				if src[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if src[j] == quote {
					j++
					break
				}
				if src[j] == '\n' {
					break
				}
				j++
			}
			advance(j)
			code = append(code, token{kind: tokString, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: line})
			continue
		}

		// Java char literal '...'
		if !isTS && b == '\'' {
			start, sl := i, line
			j := i + 1
			for j < n {
				if src[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if src[j] == '\'' {
					j++
					break
				}
				if src[j] == '\n' {
					break
				}
				j++
			}
			advance(j)
			code = append(code, token{kind: tokChar, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: line})
			continue
		}

		// TypeScript template string `...`
		if isTS && b == '`' {
			start, sl := i, line
			j := i + 1
			braceDepth := 0
			for j < n {
				if src[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if src[j] == '$' && j+1 < n && src[j+1] == '{' {
					braceDepth++
					j += 2
					continue
				}
				if braceDepth > 0 {
					if src[j] == '{' {
						braceDepth++
					} else if src[j] == '}' {
						braceDepth--
					}
					j++
					continue
				}
				if src[j] == '`' {
					j++
					break
				}
				j++
			}
			advance(j)
			code = append(code, token{kind: tokTemplate, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: line})
			continue
		}

		// TypeScript regex literal /.../flags when preceded by operator/keyword
		if isTS && b == '/' && canStartRegex(code) {
			start, sl := i, line
			j := i + 1
			inClass := false
			closed := false
			for j < n {
				c := src[j]
				if c == '\n' {
					break
				}
				if c == '\\' && j+1 < n {
					j += 2
					continue
				}
				if c == '[' {
					inClass = true
				} else if c == ']' {
					inClass = false
				} else if c == '/' && !inClass {
					j++
					for j < n && ((src[j] >= 'a' && src[j] <= 'z') || (src[j] >= 'A' && src[j] <= 'Z')) {
						j++
					}
					closed = true
					break
				}
				j++
			}
			if closed {
				advance(j)
				code = append(code, token{kind: tokPunct, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: line})
				continue
			}
		}

		// Identifier or keyword
		r, rw := utf8.DecodeRune(src[i:])
		if isIdentStart(r) {
			start, sl := i, line
			j := i + rw
			for j < n {
				r2, w2 := utf8.DecodeRune(src[j:])
				if !isIdentPart(r2) {
					break
				}
				j += w2
			}
			advance(j)
			code = append(code, token{kind: tokIdent, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: sl})
			continue
		}

		// Numbers
		if b >= '0' && b <= '9' {
			start, sl := i, line
			j := i + 1
			for j < n && (isAlphaNum(src[j]) || src[j] == '_' || src[j] == '.') {
				j++
			}
			advance(j)
			code = append(code, token{kind: tokNumber, val: string(src[start:j]), start: start, end: j, startLine: sl, endLine: sl})
			continue
		}

		// Multi-char punctuation
		start, sl := i, line
		if i+2 < n && string(src[i:i+3]) == "..." {
			advance(i + 3)
			code = append(code, token{kind: tokPunct, val: "...", start: start, end: start + 3, startLine: sl, endLine: sl})
			continue
		}
		if i+1 < n {
			two := string(src[i : i+2])
			switch two {
			case "::", "=>", "->", "==", "!=", "<=", ">=", "&&", "||", "++", "--", "+=", "-=":
				advance(i + 2)
				code = append(code, token{kind: tokPunct, val: two, start: start, end: start + 2, startLine: sl, endLine: sl})
				continue
			}
		}

		advance(i + rw)
		code = append(code, token{kind: tokPunct, val: string(src[start : start+rw]), start: start, end: start + rw, startLine: sl, endLine: sl})
	}
	return code, comments
}

func canStartRegex(prev []token) bool {
	if len(prev) == 0 {
		return true
	}
	last := prev[len(prev)-1]
	if last.kind == tokIdent {
		switch last.val {
		case "return", "throw", "case", "else", "in", "of", "typeof", "void", "delete", "new", "yield", "await":
			return true
		}
		return false
	}
	if last.kind == tokPunct {
		switch last.val {
		case ")", "]", "}":
			return false
		}
		return true
	}
	return false
}

func isIdentStart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r)
}

func isIdentPart(r rune) bool {
	return isIdentStart(r) || unicode.IsDigit(r)
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// findMatching finds the closing delimiter matching openTok at idx, or len(toks) if unbalanced.
func findMatching(toks []token, idx int, open, close string) int {
	depth := 0
	for i := idx; i < len(toks); i++ {
		if toks[i].kind != tokPunct {
			continue
		}
		if toks[i].val == open {
			depth++
		} else if toks[i].val == close {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks) - 1
}

// skipAngle skips balanced <...> generic arguments starting at idx if present.
func skipAngle(toks []token, idx int) int {
	if idx >= len(toks) || toks[idx].val != "<" {
		return idx
	}
	depth := 0
	for i := idx; i < len(toks); i++ {
		if toks[i].val == "<" {
			depth++
		} else if toks[i].val == ">" {
			depth--
			if depth == 0 {
				return i + 1
			}
		} else if toks[i].val == ";" || toks[i].val == "{" || toks[i].val == "}" {
			return idx
		}
	}
	return idx
}

func unquoteString(tok token) string {
	s := tok.val
	if tok.kind == tokTextBlock && len(s) >= 6 {
		return s[3 : len(s)-3]
	}
	if len(s) >= 2 {
		return s[1 : len(s)-1]
	}
	return s
}

func joinTokens(src []byte, toks []token, startIdx, endIdx int) string {
	if startIdx < 0 || endIdx <= startIdx || startIdx >= len(toks) {
		return ""
	}
	if endIdx > len(toks) {
		endIdx = len(toks)
	}
	return string(src[toks[startIdx].start:toks[endIdx-1].end])
}

func javadocBefore(comments []token, targetLine int) string {
	var best *token
	for i := range comments {
		c := &comments[i]
		if c.endLine >= targetLine {
			break
		}
		if strings.HasPrefix(c.val, "/**") && targetLine-c.endLine <= 5 {
			best = c
		}
	}
	if best == nil {
		return ""
	}
	s := strings.TrimSpace(best.val)
	s = strings.TrimPrefix(s, "/**")
	s = strings.TrimSuffix(s, "*/")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimSpace(l)
		l = strings.TrimPrefix(l, "*")
		lines[i] = strings.TrimSpace(l)
	}
	return truncateRunes(collapseWS(strings.Join(lines, " ")), 600)
}
