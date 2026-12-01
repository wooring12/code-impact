#!/usr/bin/env bash
# 실행 스택 전용 DB 시드 만들기 (A100 호스트에서 실행: ./image-app/restore-db.sh)
# - 원본 aof-db 는 pg_dump 로 읽기만 한다(스키마·데이터 변경 없음).
# - ci-app-db 에 템플릿 DB fineract_seed 를 만들고, 실행마다 이 템플릿을 복사해 초기화한다.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p data/app/seed
docker exec aof-db pg_dump -U postgres -Fc fineract_default > data/app/seed/fineract_default.dump
docker exec ci-app-db psql -U postgres -v ON_ERROR_STOP=1 -q \
  -c "DROP DATABASE IF EXISTS fineract_seed WITH (FORCE)" -c "CREATE DATABASE fineract_seed"
docker exec -i ci-app-db pg_restore -U postgres -d fineract_seed --no-owner --no-acl < data/app/seed/fineract_default.dump
# 시험 데이터 보정(전용 복제본에만 적용): 화면 확인용으로 상품의 최소 개설 금액을 채운다
docker exec ci-app-db psql -U postgres -d fineract_seed -v ON_ERROR_STOP=1 -q \
  -c "UPDATE m_savings_product SET min_required_opening_balance = CASE id WHEN 1 THEN 10000 ELSE 100000 END"
docker exec ci-app-db psql -U postgres -d fineract_seed -Atc \
  "select 'clients='||(select count(*) from m_client)||' savings='||(select count(*) from m_savings_account)||' tx='||(select count(*) from m_savings_account_transaction)"
