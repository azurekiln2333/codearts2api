// Exercise the new 签到配置 view and the per-account 积分 column with synthetic
// admin APIs and no real credentials.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const { chromium } = require(process.env.UI_PLAYWRIGHT_MODULE || path.join(os.tmpdir(), 'codearts2api-ui-verification/node_modules/playwright'));
let root = __dirname;
while (!fs.existsSync(path.join(root, 'go.mod'))) root = path.dirname(root);
const html = fs.readFileSync(process.env.UI_PANEL_SOURCE || path.join(root, 'internal/server/panel.html'), 'utf8')
  .replaceAll('__SERVICE_NAME__', 'codearts2api').replaceAll('__SERVICE_TITLE__', 'CodeArts2API')
  .replaceAll('__LOGO__', 'CA').replaceAll('__ACCENT__', '#0284c7');
const output = process.env.UI_OUTPUT_DIR || path.join(root, '.local-test', 'checkin-ui-' + Date.now());
fs.mkdirSync(output, { recursive: true });

const key = 'synthetic-checkin-key';
const stamp = '2026-10-30T02:00:00Z';
const accounts = [
  { name: 'acct-a', uid: 'uid-a', nickname: '开发主账号', user_name: 'dev-a', credits: 1234.5, disabled: false, cooling: false,
    active_concurrent: 0, max_concurrent: 2, err_count: 0, schedulable: true,
    checkin: { ok: true, message: '每日签到: 领取成功（100 积分）', checked_at: stamp } },
  { name: 'acct-b', uid: 'uid-b', nickname: '备用账号', user_name: 'dev-b', credits: null, disabled: false, cooling: false,
    active_concurrent: 0, max_concurrent: 1, err_count: 0, schedulable: true, checkin: null },
];
const campaigns = [
  { campaign_id: 34, title: '每日签到', status: 'ELIGIBLE', claimable: true, benefit_unit: 'CREDIT',
    benefit_amount: 100, pending_amount: 100, start_time: '2026-10-30T00:00:00+08:00', end_time: '2026-10-30T23:59:59+08:00',
    raw: { campaignId: 34, title: '每日签到', status: 'ELIGIBLE', claimable: true, access: { ticket: 'secret-ticket' } } },
  { campaign_id: 35, title: '学生认证', status: 'ELIGIBLE', claimable: false, benefit_unit: 'CREDIT', benefit_amount: 500 },
  { campaign_id: 36, title: '每日签到（昨日）', status: 'CONFIRMED', claimable: false, benefit_unit: 'CREDIT', benefit_amount: 100 },
];
const state = { calls: [], bodies: [], campaigns, listError: null, claimOK: true, claimMessage: '每日签到: 领取成功（100 积分）', listCount: 0 };
const server = http.createServer(async (req, res) => {
  const route = new URL(req.url, 'http://fixture.invalid').pathname;
  let body = '';
  for await (const chunk of req) body += chunk;
  state.calls.push(route);
  if (body) state.bodies.push({ route, body });
  const json = (status, data) => { res.writeHead(status, { 'Content-Type': 'application/json' }); res.end(JSON.stringify(data)); };
  if (route === '/favicon.ico') { res.writeHead(204); res.end(); return; }
  if (!route.startsWith('/admin/api/')) { res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' }); res.end(html); return; }
  if (req.headers.authorization !== 'Bearer ' + key) { json(401, { error: { message: 'Synthetic key required' } }); return; }
  if (route === '/admin/api/overview') {
    json(200, { stats: { total: 2, healthy: 2, cooling: 0, disabled: 0 }, accounts, models: [],
      quota: { state: 'partial', complete: false, ready_accounts: 1, counted_accounts: 2, known_remaining: 1234.5, refresh: { running: false } },
      audit: { enabled: true }, effective: {}, schedule: {} });
    return;
  }
  if (route === '/admin/api/checkin/campaigns') {
    state.listCount++;
    if (state.listError) { json(200, { ok: false, uid: 'uid-a', channel: 'PORTAL', message: state.listError, campaigns: [] }); return; }
    const payload = JSON.parse(body || '{}');
    json(200, { ok: true, uid: payload.uid, channel: payload.channel || 'PORTAL', campaigns: state.campaigns,
      message: `渠道 ${payload.channel || 'PORTAL'} 返回 ${state.campaigns.length} 个活动` });
    return;
  }
  if (route === '/admin/api/checkin/claim') {
    const payload = JSON.parse(body || '{}');
    json(200, { ok: state.claimOK, uid: payload.uid, channel: payload.channel, campaign_id: payload.campaign_id,
      credits: state.claimOK ? 100 : 0, message: state.claimMessage });
    return;
  }
  json(200, {});
});

(async () => {
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const origin = 'http://127.0.0.1:' + server.address().port;
  const browser = await chromium.launch({ headless: true, executablePath: process.env.UI_CHROME_PATH || 'C:/Program Files/Google/Chrome/Application/chrome.exe' });
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, reducedMotion: 'reduce' });
  const page = await context.newPage();
  page.setDefaultTimeout(10000);
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(origin + '/panel#accounts');
  await page.locator('#keyInput').fill(key);
  await page.locator('#loginBtn').click();
  await page.waitForFunction(() => !document.querySelector('[data-view="accounts"]').hidden);

  // 账号管理展示每账号积分，缺失值如实标为未知。
  await page.waitForSelector('#acctBody tr td:nth-child(2)');
  const creditCells = await page.$$eval('#acctBody tr', rows => rows.map(row => row.children[1]?.innerText.trim()));
  assert.ok(creditCells[0]?.includes('1,234.5'), 'account credits not rendered: ' + creditCells[0]);
  assert.ok(creditCells[1]?.includes('未知'), 'missing credits must stay unknown: ' + creditCells[1]);
  const acctActions = await page.evaluate(() => {
    const button = document.querySelector('#acctBody tr:first-child [data-act="checkin"]');
    const wrap = button.closest('.table-scroll');
    const a = button.getBoundingClientRect(), w = wrap.getBoundingClientRect();
    return a.left >= w.left - 1 && a.right <= w.right + 1;
  });
  assert.ok(acctActions, 'account row actions must stay reachable after adding the credits column');
  await page.screenshot({ path: path.join(output, 'accounts-credits.png') });

  // 签到配置页读取活动列表。
  await page.evaluate(() => { location.hash = '#checkin'; });
  await page.waitForSelector('#chkBody');
  assert.equal(await page.inputValue('#chkAccount'), 'uid-a');
  assert.equal(await page.inputValue('#chkChannel'), 'PORTAL');
  await page.click('#btnChkLoad');
  await page.waitForFunction(() => document.querySelectorAll('#chkBody tr').length === 3);
  const rows = await page.$$eval('#chkBody tr', list => list.map(row => ({
    id: row.children[0].innerText.trim(),
    status: row.children[1].innerText.trim(),
    credit: row.children[2].innerText.trim(),
    claim: row.querySelector('[data-chk-claim]')?.disabled,
  })));
  assert.ok(rows[0].id.includes('#34'), 'campaign id missing: ' + rows[0].id);
  assert.equal(rows[0].claim, false, 'claimable ELIGIBLE campaign must be claimable');
  assert.equal(rows[1].claim, true, 'non-claimable campaign must disable the button');
  assert.equal(rows[2].claim, true, 'already confirmed campaign must disable the button');
  assert.ok(rows[0].credit.includes('100'), 'benefit amount missing: ' + rows[0].credit);
  const listed = state.bodies.filter(entry => entry.route === '/admin/api/checkin/campaigns').pop();
  assert.deepEqual(JSON.parse(listed.body), { uid: 'uid-a', channel: 'PORTAL' });
  // 行操作不能被横向滚动挤出默认视区。
  const actionsVisible = await page.evaluate(() => {
    const button = document.querySelector('#chkBody tr:first-child [data-chk-claim]');
    const wrap = button.closest('.table-scroll');
    const a = button.getBoundingClientRect(), w = wrap.getBoundingClientRect();
    return a.left >= w.left - 1 && a.right <= w.right + 1;
  });
  assert.ok(actionsVisible, 'checkin row actions must be reachable without horizontal scrolling');
  await page.screenshot({ path: path.join(output, 'checkin-list.png') });

  // 原始条目可展开。
  await page.click('#chkBody tr:first-child [data-chk-raw]');
  assert.ok((await page.innerText('#chkBody')).includes('secret-ticket'), 'raw entry not shown');
  await page.screenshot({ path: path.join(output, 'checkin-raw.png') });

  // 手动领取使用列表中的活动编号与渠道。
  await page.click('#chkBody tr:first-child [data-chk-claim]');
  await page.waitForSelector('#chkResult:not([hidden])');
  const claimBody = state.bodies.filter(entry => entry.route === '/admin/api/checkin/claim').pop();
  assert.deepEqual(JSON.parse(claimBody.body), { uid: 'uid-a', channel: 'PORTAL', campaign_id: 34 });
  assert.ok((await page.innerText('#chkResult')).includes('领取成功'), 'claim result not shown');
  await page.screenshot({ path: path.join(output, 'checkin-claim.png') });

  // 领取失败也要显示上游原因。
  state.claimOK = false;
  state.claimMessage = '活动已结束';
  await page.waitForFunction(() => !document.querySelector('#chkBody [data-chk-claim]')?.disabled);
  await page.click('#chkBody tr:first-child [data-chk-claim]');
  await page.waitForFunction(() => document.querySelector('#chkResult')?.innerText.includes('活动已结束'));

  // 上游读取失败时给出可见错误，不伪造空成功。
  state.claimOK = true;
  state.listError = 'token invalid; re-login required';
  await page.click('#btnChkLoad');
  await page.waitForSelector('#chkError:not([hidden])');
  assert.ok((await page.innerText('#chkError')).includes('token invalid'), 'list error not surfaced');
  await page.screenshot({ path: path.join(output, 'checkin-error.png') });
  state.listError = null;

  // 渠道切换后列表回到未读取状态。
  await page.selectOption('#chkChannel', 'IDE');
  assert.ok((await page.innerText('#chkBody')).includes('尚未读取'), 'channel change must reset list');

  // 移动端：无文档级溢出，表格在卡片内横向滚动。
  const mobile = await context.newPage();
  await mobile.setViewportSize({ width: 390, height: 844 });
  await mobile.goto(origin + '/panel#checkin');
  await mobile.waitForFunction(() => !document.querySelector('[data-view="checkin"]').hidden);
  if (await mobile.locator('#keyInput').isVisible()) {
    await mobile.locator('#keyInput').fill(key);
    await mobile.locator('#loginBtn').click();
  }
  await mobile.waitForFunction(() => !document.querySelector('[data-view="checkin"]').hidden);
  await mobile.click('#btnChkLoad');
  await mobile.waitForFunction(() => document.querySelectorAll('#chkBody tr').length === 3);
  const overflow = await mobile.evaluate(() => ({
    scrollW: document.documentElement.scrollWidth, clientW: document.documentElement.clientWidth,
    scrollH: document.documentElement.scrollHeight, clientH: document.documentElement.clientHeight,
  }));
  assert.ok(overflow.scrollW <= overflow.clientW + 1, 'mobile horizontal overflow: ' + JSON.stringify(overflow));
  assert.ok(overflow.scrollH <= overflow.clientH + 1, 'mobile vertical overflow: ' + JSON.stringify(overflow));
  const tableFit = await mobile.evaluate(() => {
    const wrap = document.querySelector('#chkTable').closest('.table-scroll');
    return { fits: wrap.scrollWidth <= wrap.clientWidth + 1, scrollX: getComputedStyle(wrap).overflowX };
  });
  assert.ok(tableFit.fits || tableFit.scrollX === 'auto', 'wide checkin table must scroll inside its card: ' + JSON.stringify(tableFit));
  await mobile.screenshot({ path: path.join(output, 'checkin-mobile.png'), fullPage: false });

  assert.deepEqual(errors, [], 'page errors: ' + errors.join('; '));
  await browser.close();
  server.close();
  console.log('checkin browser check passed:', output);
})().catch(error => { console.error(error); server.close(); process.exit(1); });
