"""Java 소스 -> 심볼·호출 그래프 추출 (tree-sitter, 빌드 불필요).

정밀 인덱서(scip-java)와 달리 컴파일 없이 이름·선언 타입 기반으로 호출을 해석한다.
- 필드·파라미터·지역 변수 선언 타입, import, 같은 패키지, 범위 내 유일한 이름 순으로 타입을 찾는다.
- Fineract 명령 패턴(CommandWrapperBuilder -> @CommandType 핸들러)은 'dispatches' 관계로 연결한다.
- JAX-RS @Path/@GET 등은 endpoint 노드, @Entity/@Table 및 SQL 문자열은 db_table 노드로 연결한다.
"""
from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from typing import Optional

import tree_sitter_java as tsj
from tree_sitter import Language, Node, Parser

from .graph import Graph

JAVA = Language(tsj.language())
TYPE_DECLS = {
    "class_declaration": "class", "interface_declaration": "interface",
    "enum_declaration": "enum", "record_declaration": "record",
}
HTTP_VERBS = {"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD"}
SQL_HINT = re.compile(r"\b(select|insert|update|delete|from|join|where)\b", re.I)
TABLE_RE = re.compile(r"\b((?:m|acc|c|r|ref|job|x|stretchy|scheduled|batch|external|interop|request|sched)_[a-z0-9_]+)\b")
WRITE_RE = re.compile(r"\b(?:insert\s+into|update|delete\s+from|merge\s+into)\s+[`\"]?([A-Za-z][A-Za-z0-9_]*)", re.I)
REPO_BASES = {"JpaRepository", "CrudRepository", "PagingAndSortingRepository", "Repository",
              "JpaSpecificationExecutor", "ListCrudRepository"}
WRITE_NAME = re.compile(r"^(save|delete|remove|update|insert|persist|merge|flush)")
READ_NAME = re.compile(r"^(find|get|exists|count|read|query|search|load|fetch|retrieve)")


def t(n: Node | None) -> str:
    return n.text.decode("utf-8", "replace") if n is not None else ""


def walk(n: Node):
    stack = [n]
    while stack:
        x = stack.pop()
        yield x
        stack.extend(reversed(x.children))


def str_value(n: Node) -> str:
    s = t(n)
    if s.startswith('"""'):
        return s[3:-3]
    if len(s) >= 2 and s[0] == '"':
        return s[1:-1]
    return s


def simple_type(s: str) -> str:
    s = re.sub(r"@[\w.]+(\([^)]*\))?\s*", "", s or "")
    s = re.sub(r"<.*>", "", s, flags=re.S)
    s = s.replace("[]", "").replace("...", "").strip()
    return s.split(".")[-1].split()[-1] if s else ""


def split_top(s: str) -> list[str]:
    out, depth, cur = [], 0, ""
    for ch in s:
        if ch == "<":
            depth += 1
        elif ch == ">":
            depth -= 1
        if ch == "," and depth == 0:
            out.append(cur)
            cur = ""
        else:
            cur += ch
    if cur.strip():
        out.append(cur)
    return out


def generic_args(s: str) -> list[str]:
    m = re.search(r"<(.*)>", s, re.S)
    return [a.strip() for a in split_top(m.group(1))] if m else []


def modifiers(n: Node) -> Node | None:
    return next((c for c in n.children if c.type == "modifiers"), None)


def javadoc(n: Node) -> str:
    p = n.prev_named_sibling
    if p is not None and p.type in ("block_comment", "comment") and t(p).startswith("/**"):
        s = re.sub(r"^/\*\*|\*/$", "", t(p).strip())
        s = re.sub(r"^\s*\*\s?", "", s, flags=re.M)
        return re.sub(r"\s+", " ", s).strip()[:600]
    return ""


def parse_annotations(mods: Node | None) -> dict[str, dict]:
    out: dict[str, dict] = {}
    if mods is None:
        return out
    for ch in mods.children:
        if ch.type not in ("marker_annotation", "annotation"):
            continue
        name = t(ch.child_by_field_name("name")).split(".")[-1]
        args: dict = {}
        al = ch.child_by_field_name("arguments")
        if al is not None:
            for a in al.named_children:
                if a.type == "element_value_pair":
                    args[t(a.child_by_field_name("key"))] = lit_or_ref(a.child_by_field_name("value"))
                else:
                    args.setdefault("value", lit_or_ref(a))
        out[name] = args
    return out


def lit_or_ref(n: Node | None):
    if n is None:
        return None
    if n.type == "string_literal":
        return ("str", str_value(n))
    if n.type in ("identifier", "field_access", "scoped_identifier"):
        return ("ref", t(n).split(".")[-1])
    if n.type == "binary_expression":
        return ("str", "".join(str_value(x) for x in walk(n) if x.type == "string_literal"))
    if n.type == "element_value_array_initializer" and n.named_children:
        return lit_or_ref(n.named_children[0])
    return ("raw", t(n))


@dataclass(eq=False)
class JFile:
    rel: str
    pkg: str = ""
    imports: dict = field(default_factory=dict)


@dataclass(eq=False)
class JType:
    name: str
    qname: str
    kind: str
    file: JFile
    node: Node
    outer: Optional["JType"] = None
    supers_raw: list = field(default_factory=list)
    supers: list = field(default_factory=list)
    ann: dict = field(default_factory=dict)
    fields: dict = field(default_factory=dict)
    consts: dict = field(default_factory=dict)
    methods: list = field(default_factory=list)
    id: int = 0


@dataclass(eq=False)
class JMethod:
    owner: JType
    name: str
    node: Node
    params: list  # (name, type_text, is_varargs)
    ret: str
    ann: dict
    is_ctor: bool
    id: int = 0

    @property
    def qname(self) -> str:
        return f"{self.owner.qname}#{self.name}({','.join(simple_type(p[1]) for p in self.params)})"


class JavaExtractor:
    def __init__(self, repo: str, root: str, files: list[str]):
        self.repo, self.root, self.files = repo, root, files
        self.types: dict[str, JType] = {}
        self.by_simple: dict[str, list[JType]] = {}
        self.consts: dict[str, str] = {}
        self.entity_table: dict[str, str] = {}
        self.repo_entity: dict[str, JType] = {}
        self.builder_cmd: dict[str, tuple[str, str]] = {}
        self.handlers: dict[tuple[str, str], list[JMethod]] = {}
        self.endpoints: list[dict] = []
        self._tcache: dict = {}
        self.stats = {"files": 0, "types": 0, "methods": 0, "calls": 0, "dispatches": 0,
                      "endpoints": 0, "tables": 0, "parse_errors": 0}

    # ------------------------------------------------------------------ parse
    def run(self, g: Graph) -> dict:
        self.parse_all()
        for jt in self.types.values():
            ctx = jt.outer or jt
            jt.supers = [s for s in (self.resolve_type(r, jt.file, ctx) for r in jt.supers_raw) if s and s is not jt]
        self.collect_meta()
        self.emit_nodes(g)
        self.emit_edges(g)
        return self.stats

    def parse_all(self) -> None:
        parser = Parser(JAVA)
        for rel in self.files:
            with open(os.path.join(self.root, rel), "rb") as f:
                src = f.read()
            tree = parser.parse(src)
            if tree.root_node.has_error:
                self.stats["parse_errors"] += 1
            jf = JFile(rel=rel)
            for ch in tree.root_node.children:
                if ch.type == "package_declaration":
                    jf.pkg = next((t(c) for c in ch.named_children if c.type in ("scoped_identifier", "identifier")), "")
                elif ch.type == "import_declaration":
                    m = re.match(r"import\s+(static\s+)?([\w.]+?)(\.\*)?\s*;", t(ch))
                    if m and not m.group(1) and not m.group(3):
                        jf.imports[m.group(2).split(".")[-1]] = m.group(2)
                elif ch.type in TYPE_DECLS:
                    self.add_type(ch, jf, None)
            self.stats["files"] += 1

    def add_type(self, node: Node, jf: JFile, outer: JType | None) -> None:
        name = t(node.child_by_field_name("name"))
        qname = f"{outer.qname}.{name}" if outer else (f"{jf.pkg}.{name}" if jf.pkg else name)
        jt = JType(name, qname, TYPE_DECLS[node.type], jf, node, outer)
        jt.ann = parse_annotations(modifiers(node))
        for ch in node.children:
            if ch.type == "superclass":
                jt.supers_raw += [t(x) for x in ch.named_children]
            elif ch.type in ("super_interfaces", "extends_interfaces"):
                for tl in ch.named_children:
                    jt.supers_raw += [t(x) for x in (tl.named_children if tl.type == "type_list" else [tl])]
        self.types[qname] = jt
        self.by_simple.setdefault(name, []).append(jt)
        if jt.kind == "record":
            ps = node.child_by_field_name("parameters")
            for p in (ps.named_children if ps else []):
                if p.type == "formal_parameter":
                    jt.fields[t(p.child_by_field_name("name"))] = t(p.child_by_field_name("type"))
        body = node.child_by_field_name("body")
        members: list[Node] = []
        for ch in (body.named_children if body else []):
            members.extend(ch.named_children if ch.type == "enum_body_declarations" else [ch])
        for mn in members:
            if mn.type in TYPE_DECLS:
                self.add_type(mn, jf, jt)
            elif mn.type in ("field_declaration", "constant_declaration"):
                ftype = t(mn.child_by_field_name("type"))
                mtext = t(modifiers(mn))
                for d in mn.children_by_field_name("declarator"):
                    fname = t(d.child_by_field_name("name"))
                    jt.fields[fname] = ftype
                    val = d.child_by_field_name("value")
                    if val is not None and val.type == "string_literal" and (
                            "final" in mtext or mn.type == "constant_declaration" or jt.kind == "interface"):
                        jt.consts[fname] = str_value(val)
                        self.consts.setdefault(fname, str_value(val))
            elif mn.type in ("method_declaration", "constructor_declaration"):
                is_ctor = mn.type == "constructor_declaration"
                params = []
                ps = mn.child_by_field_name("parameters")
                for p in (ps.named_children if ps else []):
                    if p.type == "formal_parameter":
                        params.append((t(p.child_by_field_name("name")), t(p.child_by_field_name("type")), False))
                    elif p.type == "spread_parameter":
                        tn = next((c for c in p.named_children if c.type not in ("modifiers", "variable_declarator")), None)
                        vd = next((c for c in p.named_children if c.type == "variable_declarator"), None)
                        params.append((t(vd.child_by_field_name("name")) if vd else "_", t(tn), True))
                jt.methods.append(JMethod(jt, t(mn.child_by_field_name("name")), mn, params,
                                          "" if is_ctor else t(mn.child_by_field_name("type")),
                                          parse_annotations(modifiers(mn)), is_ctor))

    # --------------------------------------------------------------- resolve
    def resolve_type(self, text: str, jf: JFile, ctx: JType | None) -> JType | None:
        s = simple_type(text)
        if not s or not s[:1].isupper():
            return None
        key = (jf.rel, ctx.qname if ctx else "", s)
        if key in self._tcache:
            return self._tcache[key]
        res = None
        c = ctx
        while c is not None and res is None:
            res = self.types.get(f"{c.qname}.{s}")
            c = c.outer
        if res is None and s in jf.imports:
            res = self.types.get(jf.imports[s])
            if res is None:  # 범위 밖 타입을 import 함 -> 같은 이름의 범위 내 클래스로 오인하지 않는다
                self._tcache[key] = None
                return None
        if res is None:
            res = self.types.get(f"{jf.pkg}.{s}")
        if res is None:
            full = re.sub(r"<.*>", "", text, flags=re.S).strip()
            res = self.types.get(full)
        if res is None:
            cands = self.by_simple.get(s, [])
            res = cands[0] if len(cands) == 1 else None
        self._tcache[key] = res
        return res

    def ancestors(self, jt: JType) -> list[JType]:
        out, seen, stack = [], {id(jt)}, list(jt.supers)
        while stack:
            s = stack.pop(0)
            if id(s) in seen:
                continue
            seen.add(id(s))
            out.append(s)
            stack.extend(s.supers)
        return out

    def field_type(self, jt: JType, name: str) -> JType | None:
        for c in [jt] + self.ancestors(jt):
            if name in c.fields:
                return self.resolve_type(c.fields[name], c.file, c)
        if jt.outer is not None:
            return self.field_type(jt.outer, name)
        return None

    def find_methods(self, jt: JType, name: str, nargs: int) -> list[JMethod]:
        for c in [jt] + self.ancestors(jt):
            ms = [m for m in c.methods if m.name == name and not m.is_ctor]
            if ms:
                exact = [m for m in ms if len(m.params) == nargs
                         or (m.params and m.params[-1][2] and nargs >= len(m.params) - 1)]
                return exact or ms
        return []

    def const_value(self, v, jt: JType | None) -> str | None:
        if not v:
            return None
        kind, x = v
        if kind == "str":
            return x
        if kind == "ref":
            return (jt.consts.get(x) if jt else None) or self.consts.get(x)
        return None

    def repo_entity_of(self, jt: JType) -> JType | None:
        for c in [jt] + self.ancestors(jt):
            if c.qname in self.repo_entity:
                return self.repo_entity[c.qname]
        return None

    # ------------------------------------------------------------ meta pass
    def collect_meta(self) -> None:
        for jt in self.types.values():
            if "Entity" in jt.ann or "Table" in jt.ann:
                tbl = self.const_value(jt.ann.get("Table", {}).get("name") or jt.ann.get("Table", {}).get("value"), jt)
                if tbl:
                    self.entity_table[jt.qname] = tbl.lower()
            for raw in jt.supers_raw:
                base = simple_type(raw)
                args = generic_args(raw)
                if args and (base in REPO_BASES or base.endswith("Repository")):
                    ent = self.resolve_type(args[0], jt.file, jt)
                    if ent is not None:
                        self.repo_entity[jt.qname] = ent
            ct = jt.ann.get("CommandType")
            if ct:
                key = (self.const_value(ct.get("entity"), jt), self.const_value(ct.get("action"), jt))
                if all(key):
                    pcs = [m for m in jt.methods if m.name == "processCommand"] or [m for m in jt.methods if not m.is_ctor]
                    self.handlers.setdefault(key, []).extend(pcs)
        for bt in self.by_simple.get("CommandWrapperBuilder", []):
            for m in bt.methods:
                ent = act = None
                for n in walk(m.node):
                    if n.type == "assignment_expression":
                        left = t(n.child_by_field_name("left")).replace("this.", "")
                        val = self.const_value(lit_or_ref(n.child_by_field_name("right")), bt)
                        if left == "entityName" and val:
                            ent = val
                        elif left == "actionName" and val:
                            act = val
                if ent and act:
                    self.builder_cmd[m.name] = (ent, act)

    # ------------------------------------------------------------ emit nodes
    def emit_nodes(self, g: Graph) -> None:
        tables: set[str] = set(self.entity_table.values())
        for jt in self.types.values():
            body = jt.node.child_by_field_name("body")
            header = jt.node.text[: (body.start_byte - jt.node.start_byte) if body else None].decode("utf-8", "replace")
            fields_txt = "; ".join(f"{simple_type(v)} {k}" for k, v in list(jt.fields.items())[:40])
            jt.id = g.add_node(
                jt.kind, jt.name, jt.qname, repo=self.repo, path=jt.file.rel,
                start_line=jt.node.start_point[0] + 1, end_line=jt.node.end_point[0] + 1,
                signature=re.sub(r"\s+", " ", header).strip()[:500], doc=javadoc(jt.node),
                body=f"fields: {fields_txt}" if fields_txt else None,
                extra={"annotations": sorted(jt.ann), "lang": "java"})
            self.stats["types"] += 1
        for jt in self.types.values():
            if jt.outer is not None:
                g.add_edge(jt.outer.id, jt.id, "contains")
                g.db.execute("UPDATE nodes SET parent_id=? WHERE id=?", (jt.outer.id, jt.id))
            cls_path = self.const_value(jt.ann.get("Path", {}).get("value"), jt) or ""
            for m in jt.methods:
                body = m.node.child_by_field_name("body")
                sig = m.node.text[: (body.start_byte - m.node.start_byte) if body else None].decode("utf-8", "replace")
                m.id = g.add_node(
                    "constructor" if m.is_ctor else "method", m.name, m.qname, repo=self.repo, path=jt.file.rel,
                    start_line=m.node.start_point[0] + 1, end_line=m.node.end_point[0] + 1,
                    signature=re.sub(r"\s+", " ", sig).strip()[:500], doc=javadoc(m.node),
                    body=t(m.node)[:6000], parent_id=jt.id, extra={"lang": "java", "class": jt.name})
                g.add_edge(jt.id, m.id, "contains")
                self.stats["methods"] += 1
                verbs = HTTP_VERBS & set(m.ann)
                if verbs and (cls_path or "Path" in m.ann):
                    mpath = self.const_value(m.ann.get("Path", {}).get("value"), jt) or ""
                    path = "/" + "/".join(p.strip("/") for p in (cls_path, mpath) if p.strip("/"))
                    path = re.sub(r"\{[^}]*\}", "{}", path)
                    for verb in sorted(verbs):
                        ep = f"{verb} {path}"
                        eid = g.add_node("endpoint", ep, f"endpoint:{ep}", repo=self.repo, path=jt.file.rel,
                                         start_line=m.node.start_point[0] + 1, end_line=m.node.end_point[0] + 1,
                                         signature=ep, doc=(m.ann.get("Operation", {}).get("summary") or (None, ""))[1],
                                         extra={"verb": verb, "path": path})
                        g.add_edge(m.id, eid, "exposes")
                        self.endpoints.append({"id": eid, "verb": verb, "path": path})
                        self.stats["endpoints"] += 1
        self._tables = tables

    def table_id(self, g: Graph, name: str) -> int:
        name = name.lower()
        return g.add_node("db_table", name, f"table:{name}", signature=f"DB table {name}", extra={"table": name})

    # ------------------------------------------------------------ emit edges
    def emit_edges(self, g: Graph) -> None:
        for jt in self.types.values():
            for s in jt.supers:
                g.add_edge(jt.id, s.id, "inherits")
            for fname, ftype in jt.fields.items():
                ft = self.resolve_type(ftype, jt.file, jt)
                if ft is not None and ft is not jt:
                    g.add_edge(jt.id, ft.id, "injects", fname)
            if jt.qname in self.repo_entity:
                g.add_edge(jt.id, self.repo_entity[jt.qname].id, "repository_of")
            if jt.qname in self.entity_table:
                g.add_edge(jt.id, self.table_id(g, self.entity_table[jt.qname]), "maps_table")
                self.stats["tables"] += 1
            anc = self.ancestors(jt)
            for m in jt.methods:
                if not m.is_ctor:
                    for s in anc:
                        for sm in s.methods:
                            if sm.name == m.name and len(sm.params) == len(m.params) and not sm.is_ctor:
                                g.add_edge(m.id, sm.id, "overrides")
                self.analyze(g, m)

    def analyze(self, g: Graph, m: JMethod) -> None:
        body = m.node.child_by_field_name("body")
        repo_ent = self.repo_entity_of(m.owner) if m.owner.kind == "interface" else None
        if body is None:
            if repo_ent is not None and repo_ent.qname in self.entity_table:
                self.repo_table_edge(g, m.id, m.name, repo_ent)
            q = m.ann.get("Query", {}).get("value")
            if q and q[0] == "str":
                self.sql_edges(g, m.id, [q[1]])
            return
        env = {p[0]: p[1] for p in m.params}
        for n in walk(body):
            if n.type == "local_variable_declaration":
                ty = t(n.child_by_field_name("type"))
                for d in n.children_by_field_name("declarator"):
                    env[t(d.child_by_field_name("name"))] = ty
            elif n.type in ("enhanced_for_statement", "resource"):
                if n.child_by_field_name("type") is not None and n.child_by_field_name("name") is not None:
                    env[t(n.child_by_field_name("name"))] = t(n.child_by_field_name("type"))
            elif n.type == "catch_formal_parameter":
                ct = next((c for c in n.named_children if c.type == "catch_type"), None)
                if ct is not None and n.child_by_field_name("name") is not None:
                    env[t(n.child_by_field_name("name"))] = t(ct).split("|")[0]
        self._inv: dict = {}
        literals: list[str] = []
        for n in walk(body):
            if n.type == "method_invocation":
                targets, recv = self.resolve_inv(n, m, env, 0)
                line = str(n.start_point[0] + 1)
                for tm in targets:
                    g.add_edge(m.id, tm.id, "calls", line)
                    self.stats["calls"] += 1
                    if tm.owner.name == "CommandWrapperBuilder" and tm.name in self.builder_cmd:
                        for h in self.handlers.get(self.builder_cmd[tm.name], []):
                            g.add_edge(m.id, h.id, "dispatches", "/".join(self.builder_cmd[tm.name]))
                            self.stats["dispatches"] += 1
                if recv is not None:
                    ent = self.repo_entity_of(recv)
                    if ent is not None and (not targets or all(x.node.child_by_field_name("body") is None for x in targets)):
                        self.repo_table_edge(g, m.id, t(n.child_by_field_name("name")), ent)
            elif n.type == "object_creation_expression":
                ct = self.resolve_type(t(n.child_by_field_name("type")), m.owner.file, m.owner)
                if ct is not None:
                    args = n.child_by_field_name("arguments")
                    na = len(args.named_children) if args else 0
                    ctors = [c for c in ct.methods if c.is_ctor]
                    hit = [c for c in ctors if len(c.params) == na] or ctors
                    for c in hit or []:
                        g.add_edge(m.id, c.id, "instantiates", str(n.start_point[0] + 1))
                    if not hit:
                        g.add_edge(m.id, ct.id, "instantiates", str(n.start_point[0] + 1))
            elif n.type == "method_reference":
                parts = [c for c in n.children if c.is_named]
                if len(parts) >= 2:
                    obj, name = parts[0], t(parts[-1])
                    T = m.owner if obj.type == "this" else (self.expr_type(obj, m, env, 0)
                                                           or self.resolve_type(t(obj), m.owner.file, m.owner))
                    if T is not None:
                        for tm in [x for x in T.methods if x.name == name]:
                            g.add_edge(m.id, tm.id, "calls", str(n.start_point[0] + 1))
            elif n.type == "string_literal":
                literals.append(str_value(n))
        if literals:
            self.sql_edges(g, m.id, literals)

    def repo_table_edge(self, g: Graph, mid: int, name: str, ent: JType) -> None:
        tbl = self.entity_table.get(ent.qname)
        if not tbl:
            return
        if WRITE_NAME.match(name):
            g.add_edge(mid, self.table_id(g, tbl), "writes_table", f"repository.{name}")
        elif READ_NAME.match(name):
            g.add_edge(mid, self.table_id(g, tbl), "reads_table", f"repository.{name}")

    def sql_edges(self, g: Graph, mid: int, literals: list[str]) -> None:
        sql = "\n".join(s for s in literals if SQL_HINT.search(s))
        if not sql:
            return
        writes = {w.lower() for w in WRITE_RE.findall(sql) if TABLE_RE.fullmatch(w.lower())}
        reads = set(TABLE_RE.findall(sql.lower())) - writes
        for w in writes:
            g.add_edge(mid, self.table_id(g, w), "writes_table", "sql")
        for r in reads:
            g.add_edge(mid, self.table_id(g, r), "reads_table", "sql")

    def resolve_inv(self, inv: Node, m: JMethod, env: dict, depth: int):
        if inv.id in self._inv:
            return self._inv[inv.id]
        res: tuple[list[JMethod], JType | None] = ([], None)
        if depth <= 12:
            name = t(inv.child_by_field_name("name"))
            obj = inv.child_by_field_name("object")
            args = inv.child_by_field_name("arguments")
            nargs = len(args.named_children) if args else 0
            if obj is None:
                c = m.owner
                while c is not None:
                    found = self.find_methods(c, name, nargs)
                    if found:
                        res = (found, c)
                        break
                    c = c.outer
            elif obj.type == "super":
                for s in m.owner.supers:
                    found = self.find_methods(s, name, nargs)
                    if found:
                        res = (found, s)
                        break
            else:
                T = self.expr_type(obj, m, env, depth + 1)
                if T is not None:
                    res = (self.find_methods(T, name, nargs), T)
        self._inv[inv.id] = res
        return res

    def expr_type(self, e: Node, m: JMethod, env: dict, depth: int) -> JType | None:
        if depth > 12 or e is None:
            return None
        ty = e.type
        if ty == "identifier":
            nm = t(e)
            if nm in env:
                return self.resolve_type(env[nm], m.owner.file, m.owner)
            ft = self.field_type(m.owner, nm)
            if ft is not None:
                return ft
            return self.resolve_type(nm, m.owner.file, m.owner) if nm[:1].isupper() else None
        if ty == "this":
            return m.owner
        if ty == "field_access":
            obj = e.child_by_field_name("object")
            fld = t(e.child_by_field_name("field"))
            base = m.owner if obj is not None and obj.type == "this" else self.expr_type(obj, m, env, depth + 1)
            if base is None:
                return self.resolve_type(t(e), m.owner.file, m.owner)
            return self.field_type(base, fld) or self.types.get(f"{base.qname}.{fld}")
        if ty == "method_invocation":
            targets, _ = self.resolve_inv(e, m, env, depth + 1)
            for x in targets:
                if x.ret:
                    r = self.resolve_type(x.ret, x.owner.file, x.owner)
                    if r is not None:
                        return r
            return None
        if ty == "object_creation_expression":
            return self.resolve_type(t(e.child_by_field_name("type")), m.owner.file, m.owner)
        if ty == "cast_expression":
            return self.resolve_type(t(e.child_by_field_name("type")), m.owner.file, m.owner)
        if ty == "parenthesized_expression" and e.named_children:
            return self.expr_type(e.named_children[0], m, env, depth + 1)
        if ty == "scoped_identifier":
            return self.resolve_type(t(e), m.owner.file, m.owner)
        return None
