-- AI-Coder 흐름 화면 실행 기록 (SQLite). 세션 기록 원문은 복사하지 않고 파일 경로·위치만 둔다.
CREATE TABLE IF NOT EXISTS run (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  scenario_id   TEXT,
  title         TEXT NOT NULL,
  requirement   TEXT NOT NULL,
  status        TEXT NOT NULL DEFAULT '진행' CHECK (status IN ('진행','승인','반려','중단')),
  phase         TEXT NOT NULL DEFAULT '분석 중',   -- 분석 중·개발 대기·개발 중·확인 중·확인 완료·종료
  started_at    TEXT NOT NULL,
  ended_at      TEXT,
  started_by    TEXT,
  closed_by     TEXT,
  session_id    TEXT,
  rollout_path  TEXT,
  rollout_pos   INTEGER NOT NULL DEFAULT 0,
  manifest_json TEXT NOT NULL DEFAULT '{}',        -- 저장소 커밋·모델·Codex 버전·AGENTS.md 해시·그래프 생성 시각
  tokens_json   TEXT NOT NULL DEFAULT '{}',
  patch_path    TEXT,
  arch_json     TEXT,                              -- 종료 시점 아키텍처 표시 보관
  note          TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_run_active ON run(status) WHERE status = '진행';   -- 동시 실행 1건

CREATE TABLE IF NOT EXISTS run_turn (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id      INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  seq         INTEGER NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('분석','개발','자동 재시도','추가')),
  source      TEXT NOT NULL DEFAULT '화면',        -- 화면(요건 입력) · 터미널(직접 입력) · 자동
  prompt      TEXT NOT NULL,
  sent_at     TEXT NOT NULL,
  sent_by     TEXT,
  turn_id     TEXT,                                -- Codex turn id
  started_at  TEXT,
  ended_at    TEXT,
  duration_ms INTEGER,
  answer      TEXT,
  UNIQUE (run_id, seq)
);

CREATE TABLE IF NOT EXISTS run_step (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id     INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  step       INTEGER NOT NULL CHECK (step BETWEEN 1 AND 7),
  started_at TEXT NOT NULL,
  ended_at   TEXT,
  kind       TEXT NOT NULL DEFAULT '모델' CHECK (kind IN ('모델','검증','대기'))
);
CREATE INDEX IF NOT EXISTS ix_run_step ON run_step(run_id, step);

CREATE TABLE IF NOT EXISTS run_file (
  run_id    INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  repo      TEXT NOT NULL,
  path      TEXT NOT NULL,
  predicted INTEGER NOT NULL DEFAULT 0,
  pred_kind TEXT,                                  -- 수정·신규 (AI가 적은 값)
  modified  INTEGER NOT NULL DEFAULT 0,
  mod_kind  TEXT,                                  -- 수정·신규·삭제 (git 상태)
  confirmed INTEGER,                               -- 승인 시 확정(NULL = 미확정)
  PRIMARY KEY (run_id, repo, path)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS run_check (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id     INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  round      INTEGER NOT NULL,
  name       TEXT NOT NULL,
  status     TEXT NOT NULL CHECK (status IN ('대기','진행','통과','실패','건너뜀')),
  started_at TEXT,
  ended_at   TEXT,
  detail     TEXT,
  log_path   TEXT
);
CREATE INDEX IF NOT EXISTS ix_run_check ON run_check(run_id, round);

CREATE TABLE IF NOT EXISTS run_shot (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id  INTEGER NOT NULL REFERENCES run(id) ON DELETE CASCADE,
  round   INTEGER NOT NULL,
  screen  TEXT NOT NULL,
  variant TEXT NOT NULL CHECK (variant IN ('전','후')),
  path    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS audit (
  id     INTEGER PRIMARY KEY AUTOINCREMENT,
  ts     TEXT NOT NULL,
  actor  TEXT,
  action TEXT NOT NULL,
  run_id INTEGER,
  detail TEXT
);
