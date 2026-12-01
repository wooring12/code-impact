"""작업본 diff → 그래프 심볼 매핑(변경 전 줄 번호 기준) 단위 테스트.  실행: python -m unittest discover -s tests"""
import unittest

from codeimpact import impact
from codeimpact.graph import Graph

DIFF = """diff --git a/src/A.java b/src/A.java
--- a/src/A.java
+++ b/src/A.java
@@ -12,2 +12,5 @@ class A {
-    old1
-    old2
+    n1
+    n2
+    n3
+    n4
+    n5
@@ -40,0 +44,3 @@ class A {
+    added only
+    x
+    y
diff --git a/src/New.java b/src/New.java
new file mode 100644
--- /dev/null
+++ b/src/New.java
@@ -0,0 +1,3 @@
+class New {
+}
+
"""


class DiffMapTest(unittest.TestCase):
    def test_old_side_ranges(self):
        files = impact.parse_diff_old(DIFF)
        self.assertEqual(files["src/A.java"], [(12, 13), (40, 41)])
        self.assertEqual(files["src/New.java"], [])          # 새 파일은 변경 전 위치 없음(파일은 유지)

    def test_changed_symbols_use_old_lines(self):
        g = Graph(":memory:")
        cid = g.add_node("class", "A", "p.A", repo="r", path="src/A.java", start_line=1, end_line=60)
        g.add_node("method", "first", "p.A#first()", repo="r", path="src/A.java", start_line=10, end_line=14, parent_id=cid)
        g.add_node("method", "second", "p.A#second()", repo="r", path="src/A.java", start_line=38, end_line=42, parent_id=cid)
        # 변경 후 줄 번호(44~46)로 찾으면 이 메서드가 잡힌다 → 변경 전 번호를 쓰면 잡히면 안 된다
        g.add_node("method", "third", "p.A#third()", repo="r", path="src/A.java", start_line=44, end_line=50, parent_id=cid)
        g.commit()
        ranges = impact.parse_diff_old(DIFF)["src/A.java"]
        names = [r["name"] for r in impact.changed_symbols(g, "r", "src/A.java", ranges)]
        self.assertEqual(names, ["first", "second"])

    def test_gap_falls_back_to_class(self):
        g = Graph(":memory:")
        cid = g.add_node("class", "A", "p.A", repo="r", path="src/A.java", start_line=1, end_line=60)
        g.add_node("method", "m", "p.A#m()", repo="r", path="src/A.java", start_line=50, end_line=55, parent_id=cid)
        g.commit()
        names = [r["name"] for r in impact.changed_symbols(g, "r", "src/A.java", [(20, 21)])]
        self.assertEqual(names, ["A"])


if __name__ == "__main__":
    unittest.main()
