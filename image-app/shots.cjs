// 화면 캡처·화면 인수 확인. 사용: node shots.cjs <spec.json>
// spec: { outDir, lang, login:{user,pass}, variants:{ 전:{web,api}, 후:{web,api} }, screens:[{name, path, wait, actions:[..], asserts:[..]}] }
// asserts(후 화면만): {text} 문구 있음 · {selector} 요소 있음 · {absent} 문구 없음
// 웹앱의 API 주소는 assets/env.js 응답을 가로채 지정한다(작업본 파일은 건드리지 않는다).
const { chromium } = require('/usr/local/lib/node_modules/playwright');
const fs = require('fs');
const path = require('path');

(async () => {
  const spec = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
  fs.mkdirSync(spec.outDir, { recursive: true });
  const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage'] });
  const result = { shots: [], asserts: [], errors: [] };
  for (const [variant, base] of Object.entries(spec.variants)) {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, locale: 'ko-KR', ignoreHTTPSErrors: true });
    const envJs = `(function (w) { w.env = w.env || {};
      w.env.fineractApiUrls = ${JSON.stringify(base.api)}; w.env.fineractApiUrl = ${JSON.stringify(base.api)};
      w.env.apiProvider = '/fineract-provider/api'; w.env.apiVersion = '/v1';
      w.env.fineractPlatformTenantId = 'default'; w.env.fineractPlatformTenantIds = 'default';
      w.env.defaultLanguage = ${JSON.stringify(spec.lang || 'ko-KO')}; w.env.supportedLanguages = 'ko-KO,en-US';
    })(window);`;
    await ctx.route('**/assets/env.js', (r) => r.fulfill({ contentType: 'application/javascript', body: envJs }));
    const page = await ctx.newPage();
    page.setDefaultTimeout(20000);
    try {
      await page.goto(`${base.web}/#/login`, { waitUntil: 'domcontentloaded' });
      await page.fill('input[formcontrolname="username"]', spec.login.user);
      await page.fill('input[formcontrolname="password"]', spec.login.pass);
      // 로그인 버튼은 사용자 정의 컴포넌트라 type=submit 버튼이 없을 수 있다 → 폼 제출(Enter), 안 되면 버튼 클릭
      await page.press('input[formcontrolname="password"]', 'Enter');
      await page.waitForTimeout(1500);
      if (page.url().includes('login')) await page.click('.login-submit-button button, .login-submit-button', { timeout: 5000 }).catch(() => {});
      await page.waitForURL((u) => !u.hash.includes('login'), { timeout: 30000 });
      await page.waitForTimeout(1500);
    } catch (e) {
      result.errors.push(`${variant} 로그인 실패: ${String(e).slice(0, 200)}`);
      await page.screenshot({ path: path.join(spec.outDir, `${variant}-login-error.png`) }).catch(() => {});
      await ctx.close();
      continue;
    }
    for (const [i, sc] of spec.screens.entries()) {
      const file = `${variant === '전' ? 'before' : 'after'}-${i + 1}.png`;
      try {
        await page.goto(`${base.web}/#${sc.path}`, { waitUntil: 'domcontentloaded' });
        await page.waitForLoadState('networkidle', { timeout: 20000 }).catch(() => {});
        await page.waitForTimeout(sc.wait || 1500);
        for (const a of sc.actions || []) {
          if (a.click) await page.click(a.click, { timeout: 8000 }).catch((e) => result.errors.push(`${variant} ${sc.name} 클릭 실패 ${a.click}`));
          if (a.fill) await page.fill(a.fill, a.value || '', { timeout: 8000 }).catch(() => result.errors.push(`${variant} ${sc.name} 입력 실패 ${a.fill}`));
          if (a.wait) await page.waitForTimeout(a.wait);
        }
        await page.screenshot({ path: path.join(spec.outDir, file), fullPage: !!sc.fullPage });
        result.shots.push({ screen: sc.name, variant, file });
        if (variant === '후') {
          const body = await page.innerText('body');
          for (const as of sc.asserts || []) {
            let ok = false, detail = '';
            if (as.text) { ok = body.includes(as.text); detail = `화면 문구 "${as.text}"`; }
            if (as.selector) { ok = (await page.locator(as.selector).count()) > 0; detail = `화면 요소 ${as.selector}`; }
            if (as.absent) { ok = !body.includes(as.absent); detail = `화면 문구 "${as.absent}" 없음`; }
            result.asserts.push({ screen: sc.name, name: as.name || detail, ok, detail });
          }
        }
      } catch (e) {
        result.errors.push(`${variant} ${sc.name} 캡처 실패: ${String(e).slice(0, 200)}`);
      }
    }
    await ctx.close();
  }
  await browser.close();
  fs.writeFileSync(path.join(spec.outDir, 'shots.json'), JSON.stringify(result, null, 1));
  console.log(JSON.stringify(result));
})().catch((e) => { console.error(String(e)); process.exit(1); });
