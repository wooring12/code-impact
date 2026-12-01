"""Angular(TypeScript) 소스 -> 화면·서비스·HTTP 호출 그래프 추출 (tree-sitter).

- @Component/@Injectable 클래스, 생성자·inject() 주입 필드 타입으로 서비스 호출을 해석한다.
- this.http.get/post/... 의 URL을 정규화해 Java endpoint 노드와 연결한다(link_http).
- *routing*.ts 의 경로 정의는 ui_route 노드(화면 주소)로 만들고 컴포넌트·리졸버와 연결한다.
- 컴포넌트 템플릿(HTML)의 하위 컴포넌트 태그는 'renders' 관계로 연결한다.
"""
from __future__ import annotations

import os
import re
from dataclasses import dataclass, field

import tree_sitter_typescript as tsts
from tree_sitter import Language, Node, Parser

from .extract_java import t, walk
from .graph import Graph

TS = Language(tsts.language_typescript())
HTTP_METHODS = {"get": "GET", "post": "POST", "put": "PUT", "delete": "DELETE", "patch": "PATCH"}


def type_name(s: str) -> str:
    s = s.lstrip(":").strip()
    s = re.sub(r"<.*>", "", s, flags=re.S)
    return s.split("|")[0].strip().split(".")[-1]


@dataclass(eq=False)
class TsClass:
    name: str
    rel: str
    node: Node
    kind: str
    selector: str = ""
    template_url: str = ""
    fields: dict = field(default_factory=dict)
    consts: dict = field(default_factory=dict)
    methods: list = field(default_factory=list)
    id: int = 0

    @property
    def qname(self) -> str:
        return f"ts:{self.rel}#{self.name}"


@dataclass(eq=False)
class TsMethod:
    owner: TsClass
    name: str
    node: Node
    id: int = 0

    @property
    def qname(self) -> str:
        return f"ts:{self.owner.rel}#{self.owner.name}.{self.name}"


def decorators(cnode: Node) -> list[Node]:
    decs = [c for c in cnode.children if c.type == "decorator"]
    if cnode.parent is not None and cnode.parent.type == "export_statement":
        decs += [c for c in cnode.parent.children if c.type == "decorator"]
    return decs


def obj_pairs(obj: Node | None) -> dict[str, Node]:
    out: dict[str, Node] = {}
    if obj is None or obj.type != "object":
        return out
    for p in obj.named_children:
        if p.type == "pair":
            out[t(p.child_by_field_name("key")).strip("'\"")] = p.child_by_field_name("value")
    return out


def str_of(n: Node | None) -> str | None:
    if n is None:
        return None
    if n.type == "string":
        return t(n)[1:-1]
    if n.type == "template_string":
        return re.sub(r"\$\{[^}]*\}", "{}", t(n)[1:-1])
    return None


class TsExtractor:
    def __init__(self, repo: str, root: str, files: list[str]):
        self.repo, self.root, self.files = repo, root, files
        self.classes: dict[str, list[TsClass]] = {}
        self.http_calls: list[tuple[int, str, str]] = []  # (method id, VERB, url)
        self.route_files: list[tuple[str, Node]] = []
        self.stats = {"files": 0, "classes": 0, "methods": 0, "calls": 0, "http_calls": 0,
                      "routes": 0, "renders": 0, "parse_errors": 0}
        self._trees = []

    def run(self, g: Graph) -> dict:
        parser = Parser(TS)
        for rel in self.files:
            with open(os.path.join(self.root, rel), "rb") as f:
                tree = parser.parse(f.read())
            self._trees.append(tree)
            if tree.root_node.has_error:
                self.stats["parse_errors"] += 1
            self.stats["files"] += 1
            for n in walk(tree.root_node):
                if n.type in ("class_declaration", "abstract_class_declaration"):
                    self.add_class(n, rel)
            if "routing" in os.path.basename(rel) or rel.endswith(".routes.ts"):
                self.route_files.append((rel, tree.root_node))
        self.emit(g)
        return self.stats

    def add_class(self, n: Node, rel: str) -> None:
        name = t(n.child_by_field_name("name"))
        kind, selector, tmpl = "ts_class", "", ""
        for d in decorators(n):
            call = next((c for c in d.named_children if c.type == "call_expression"), None)
            dname = t(call.child_by_field_name("function")) if call is not None else t(d.named_children[0]) if d.named_children else ""
            args = call.child_by_field_name("arguments") if call is not None else None
            pairs = obj_pairs(args.named_children[0] if args is not None and args.named_children else None)
            if dname == "Component":
                kind = "ts_component"
                selector = str_of(pairs.get("selector")) or ""
                tmpl = str_of(pairs.get("templateUrl")) or ""
            elif dname == "Injectable":
                kind = "ts_resolver" if name.endswith("Resolver") else "ts_service"
        if kind == "ts_class" and name.endswith("Resolver"):
            kind = "ts_resolver"
        c = TsClass(name, rel, n, kind, selector, tmpl)
        body = n.child_by_field_name("body")
        for mem in (body.named_children if body else []):
            if mem.type == "method_definition":
                mname = t(mem.child_by_field_name("name"))
                if mname == "constructor":
                    ps = mem.child_by_field_name("parameters")
                    for p in (ps.named_children if ps else []):
                        if p.type in ("required_parameter", "optional_parameter"):
                            ty = p.child_by_field_name("type")
                            pat = p.child_by_field_name("pattern")
                            if ty is not None and pat is not None:
                                c.fields[t(pat)] = type_name(t(ty))
                c.methods.append(TsMethod(c, mname, mem))
            elif mem.type in ("public_field_definition", "field_definition"):
                fname = t(mem.child_by_field_name("name"))
                ty = mem.child_by_field_name("type")
                val = mem.child_by_field_name("value")
                if ty is not None:
                    c.fields[fname] = type_name(t(ty))
                if val is not None and val.type in ("string", "template_string"):
                    c.consts[fname] = self.url_of(val, None, c) or ""
                if val is not None and val.type == "call_expression" and t(val.child_by_field_name("function")) == "inject":
                    a = val.child_by_field_name("arguments")
                    if a is not None and a.named_children:
                        c.fields[fname] = type_name(t(a.named_children[0]))
        self.classes.setdefault(name, []).append(c)

    def cls(self, name: str) -> TsClass | None:
        cands = self.classes.get(name, [])
        return cands[0] if len(cands) == 1 else None

    def emit(self, g: Graph) -> None:
        all_classes = [c for cs in self.classes.values() for c in cs]
        for c in all_classes:
            body = c.node.child_by_field_name("body")
            header = c.node.text[: (body.start_byte - c.node.start_byte) if body else None].decode("utf-8", "replace")
            c.id = g.add_node(c.kind, c.name, c.qname, repo=self.repo, path=c.rel,
                              start_line=c.node.start_point[0] + 1, end_line=c.node.end_point[0] + 1,
                              signature=re.sub(r"\s+", " ", header).strip()[:400],
                              doc=f"selector={c.selector} template={c.template_url}" if c.selector else None,
                              body="fields: " + "; ".join(f"{k}:{v}" for k, v in c.fields.items()),
                              extra={"lang": "ts", "selector": c.selector, "templateUrl": c.template_url})
            self.stats["classes"] += 1
            for m in c.methods:
                b = m.node.child_by_field_name("body")
                sig = m.node.text[: (b.start_byte - m.node.start_byte) if b else None].decode("utf-8", "replace")
                sig = re.sub(r"\s+", " ", sig).strip()[:300]
                m.id = g.add_node("ts_method", m.name, m.qname, repo=self.repo, path=c.rel,
                                  start_line=m.node.start_point[0] + 1, end_line=m.node.end_point[0] + 1,
                                  signature=f"{c.name}.{sig}",
                                  body=t(m.node)[:6000], parent_id=c.id, extra={"lang": "ts", "class": c.name})
                g.add_edge(c.id, m.id, "contains")
                self.stats["methods"] += 1
        for c in all_classes:
            for m in c.methods:
                self.analyze(g, c, m)
        self.templates(g, all_classes)
        self.routes(g)

    def analyze(self, g: Graph, c: TsClass, m: TsMethod) -> None:
        body = m.node.child_by_field_name("body")
        if body is None:
            return
        for n in walk(body):
            if n.type != "call_expression":
                continue
            fn = n.child_by_field_name("function")
            if fn is None or fn.type != "member_expression":
                continue
            prop = t(fn.child_by_field_name("property"))
            obj = fn.child_by_field_name("object")
            line = str(n.start_point[0] + 1)
            if obj is not None and obj.type == "this":
                for tm in [x for x in c.methods if x.name == prop]:
                    g.add_edge(m.id, tm.id, "calls", line)
                    self.stats["calls"] += 1
                continue
            if obj is None or obj.type != "member_expression" or t(obj.child_by_field_name("object")) != "this":
                continue
            fname = t(obj.child_by_field_name("property"))
            ftype = c.fields.get(fname, "")
            if (ftype == "HttpClient" or fname == "http") and prop in HTTP_METHODS:
                args = n.child_by_field_name("arguments")
                url = self.url_of(args.named_children[0] if args is not None and args.named_children else None, body, c)
                if url:
                    self.http_calls.append((m.id, HTTP_METHODS[prop], url))
                    self.stats["http_calls"] += 1
                continue
            target = self.cls(ftype)
            if target is not None:
                for tm in [x for x in target.methods if x.name == prop]:
                    g.add_edge(m.id, tm.id, "calls", line)
                    self.stats["calls"] += 1

    def url_of(self, n: Node | None, body: Node | None, c: TsClass | None = None, depth: int = 0) -> str | None:
        """URL 인자를 문자열로 복원한다. 알 수 없는 부분은 '{}'(아무 경로 조각)로 둔다."""
        if n is None or depth > 4:
            return None
        if n.type == "string":
            return t(n)[1:-1]
        if n.type == "template_string":
            raw, out, pos = n.text, "", n.start_byte + 1  # 여는 ` 다음부터
            for ch in n.children:
                if ch.type == "template_substitution":
                    out += raw[pos - n.start_byte: ch.start_byte - n.start_byte].decode("utf-8", "replace")
                    expr = ch.named_children[0] if ch.named_children else None
                    out += self.url_of(expr, body, c, depth + 1) or "{}"
                    pos = ch.end_byte
            out += raw[pos - n.start_byte: n.end_byte - n.start_byte - 1].decode("utf-8", "replace")
            return out
        if n.type == "member_expression" and t(n.child_by_field_name("object")) == "this" and c is not None:
            return c.consts.get(t(n.child_by_field_name("property")))
        if n.type == "binary_expression":
            left = self.url_of(n.child_by_field_name("left"), body, c, depth + 1)
            right = self.url_of(n.child_by_field_name("right"), body, c, depth + 1)
            if left is None and right is None:
                return None
            return (left if left is not None else "{}") + (right if right is not None else "{}")
        if n.type == "identifier" and body is not None:
            name = t(n)
            for d in walk(body):
                if d.type == "variable_declarator" and t(d.child_by_field_name("name")) == name:
                    return self.url_of(d.child_by_field_name("value"), body, c, depth + 1)
        return None

    def templates(self, g: Graph, all_classes: list[TsClass]) -> None:
        by_selector = {c.selector: c for c in all_classes if c.selector}
        for c in all_classes:
            if not c.template_url:
                continue
            p = os.path.normpath(os.path.join(self.root, os.path.dirname(c.rel), c.template_url))
            if not os.path.isfile(p):
                continue
            with open(p, encoding="utf-8", errors="replace") as f:
                tags = set(re.findall(r"<([a-z][\w-]*)", f.read()))
            for tag in tags & set(by_selector):
                child = by_selector[tag]
                if child is not c:
                    g.add_edge(c.id, child.id, "renders", tag)
                    self.stats["renders"] += 1

    def routes(self, g: Graph) -> None:
        for rel, root in self.route_files:
            for n in walk(root):
                if n.type != "object":
                    continue
                pairs = obj_pairs(n)
                if "path" not in pairs or str_of(pairs["path"]) is None:
                    continue
                segs, a = [], n
                while a is not None:
                    if a.type == "object":
                        pp = obj_pairs(a).get("path")
                        if pp is not None and str_of(pp) is not None and str_of(pp):
                            segs.append(str_of(pp))
                    a = a.parent
                full = "/" + "/".join(reversed(segs))
                comp = pairs.get("component")
                resolve = obj_pairs(pairs.get("resolve"))
                if comp is None and not resolve:
                    continue
                rid = g.add_node("ui_route", full, f"route:{rel}:{full}", repo=self.repo, path=rel,
                                 start_line=n.start_point[0] + 1, end_line=n.end_point[0] + 1,
                                 signature=f"UI route {full} ({os.path.dirname(rel)})",
                                 extra={"lang": "ts", "module": os.path.dirname(rel)})
                self.stats["routes"] += 1
                if comp is not None and self.cls(t(comp)) is not None:
                    g.add_edge(rid, self.cls(t(comp)).id, "routes_to")
                for v in resolve.values():
                    rc = self.cls(t(v))
                    if rc is not None:
                        g.add_edge(rid, rc.id, "resolves")


def norm_segments(url: str) -> list[str]:
    url = url.split("?")[0]
    segs = [s for s in url.strip().split("/") if s]
    segs = ["{}" if "{}" in s else s for s in segs]
    if not segs or segs[0] not in ("v1", "v2"):
        segs = ["v1"] + segs
    return segs


def link_http(g: Graph, calls: list[tuple[int, str, str]], endpoints: list[dict]) -> dict:
    eps = [(e["id"], e["verb"], [s for s in e["path"].split("/") if s]) for e in endpoints]
    linked = unmatched = 0
    for mid, verb, url in calls:
        segs = norm_segments(url)
        if len(segs) < 2 or segs[1] == "{}":  # 리소스 이름을 모르는 URL(변수 기반 주소)은 연결하지 않는다
            unmatched += 1
            continue
        best, best_score = [], -1
        for eid, ev, es in eps:
            if ev != verb or len(es) != len(segs):
                continue
            if all(a == b or a == "{}" or b == "{}" for a, b in zip(segs, es)):
                score = sum(a == b for a, b in zip(segs, es))
                if score > best_score:
                    best, best_score = [eid], score
                elif score == best_score:
                    best.append(eid)
        for eid in best:
            g.add_edge(mid, eid, "http_calls", f"{verb} {url}")
        if best:
            linked += 1
        else:
            unmatched += 1
    return {"http_linked": linked, "http_unmatched": unmatched}
