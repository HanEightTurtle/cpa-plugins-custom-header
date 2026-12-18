// Real-browser integration checks, run by UI_SMOKE=1 make integration.
const assert = require('node:assert/strict');
let playwright;
try { playwright = require(process.env.PLAYWRIGHT_MODULE || 'playwright'); }
catch { playwright = require('/usr/local/lib/node_modules/@playwright/mcp/node_modules/playwright'); }

(async () => {
  const [base, key] = process.argv.slice(2);
  const browser = process.env.PLAYWRIGHT_MCP_ENDPOINT
    ? await playwright.chromium.connect(process.env.PLAYWRIGHT_MCP_ENDPOINT, { exposeNetwork:'<loopback>' })
    : await playwright.chromium.launch({ headless:true });
  const context = await browser.newContext({ viewport:{ width:1440, height:1100 }, colorScheme:'light' });
  try {
    await context.addInitScript(({ key }) => {
      localStorage.setItem('cli-proxy-auth', JSON.stringify({ state:{ managementKey:key, rememberPassword:true, apiBase:location.origin } }));
    }, { key });
    const page = await context.newPage(), errors = [];
    let acceptDiscard = true, dialogs = 0;
    page.on('pageerror', error => errors.push(error.message));
    page.on('dialog', async dialog => { dialogs++; if (acceptDiscard) await dialog.accept(); else await dialog.dismiss(); });
    await page.clock.install();
    await page.goto(base + '/v0/resource/plugins/custom-header/settings');
    const ready = () => page.waitForFunction(() => !document.querySelector('#refresh').disabled);
    const refreshed = async () => { await page.locator('#refresh').click(); await ready(); };
    const saved = async () => {
      await page.locator('#apply').click();
      await page.waitForFunction(() => (/配置已保存|已停用 (Codex|Claude)/).test(document.querySelector('#notice').textContent));
      await ready();
    };
    const status = () => page.evaluate(() => window.customHeaderAPI('status'));
    await ready();
    assert.equal(await page.locator('[role=tab]').count(), 2);
    await page.locator('.gatekeeper > summary').click();
    await page.locator('#codex-min').fill('0.150.0');
    await page.locator('#save-gate').click();
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('最低版本已保存'));
    assert.equal((await status()).gatekeeper.codex_min_version, '0.150.0');
    await page.locator('#codex-min').fill('bad-version');
    await page.locator('#save-gate').click();
    await page.waitForFunction(() => document.querySelector('#notice').classList.contains('error'));
    assert.equal(await page.locator('#codex-min').inputValue(), 'bad-version');
    assert.equal((await status()).gatekeeper.codex_min_version, '0.150.0');
    await page.locator('#codex-min').fill('');
    await page.locator('#save-gate').click();
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('最低版本已保存'));
    await page.locator('.gatekeeper > summary').click();

    await page.locator('#tab-codex').click();
    const records = await page.evaluate(async () => (await window.customHeaderAPI('records')).records);
    const codexRecords = records.filter(r => r.family === 'codex');
    assert.ok(codexRecords.length >= 2);
    assert.equal(await page.locator('.key-group').count(), new Set(codexRecords.map(r => r.caller_id)).size);
    for (const group of await page.locator('.key-group').all()) assert.ok(await group.locator('.record').count() <= 5);
    assert.equal(await page.locator('.record .difference').count(), codexRecords.length - new Set(codexRecords.map(r => r.caller_id)).size);
    await page.locator('.record').first().click();
    const selectedID = await page.locator('.record.selected').getAttribute('data-record-id');
    const original = codexRecords.find(r => r.id === selectedID);
    assert.equal(await page.locator('#field-user-agent').inputValue(), original.headers['User-Agent']);
    await page.locator('#comparison > summary').click();
    await page.locator('#detail .configuration-comparison').waitFor();
    assert.deepEqual(await page.locator('#detail .configuration-comparison > thead > tr > th').allTextContents(), ['字段', '编辑值', '原生值（内置默认）', '应用预测（当前草稿）']);
    const nativeUA = () => page.locator('.configuration-comparison > tbody > tr[data-field="User-Agent"] > td').nth(2).locator('code');
    const builtinUA = await nativeUA().textContent();
    assert.match(builtinUA, /codex-tui\/0\.154\.0/);
    const metadataRows = (await page.locator('#detail .configuration-comparison tbody tr td:first-child').allTextContents()).filter(name => name.startsWith('X-Codex-Turn-Metadata'));
    assert.deepEqual(metadataRows, ['X-Codex-Turn-Metadata.installation_id']);
    assert.match(await page.locator('#detail').textContent(), /上次发送前日志/);
    await page.locator('.metadata-locations > summary').click();
    assert.deepEqual(await page.locator('.metadata-locations tbody tr').evaluateAll(rows => rows.map(row => row.dataset.location)), ['header', 'body_turn_metadata', 'body_installation_id']);
    const derivedValue = (section, location, name) => page.locator(`${section} tr[data-location="${location}"][data-field="${name}"] td:last-child`);
    for (const section of ['.derived-preview', '.derived-plugin', '.derived-reference']) {
      assert.equal(await page.locator(`${section} tbody tr`).count(), 4);
      assert.equal(await page.locator(`${section} [data-field="sandbox_mode"]`).count(), 0);
      assert.equal(await page.locator(`${section} input, ${section} textarea`).count(), 0);
      assert.match(await derivedValue(section, 'header', 'workspaces').textContent(), section === '.derived-preview' ? /C:\\Users\\developer\\Documents\\demo/ : /\/home\/developer\/Documents\/demo/);
      assert.match(await derivedValue(section, 'body', 'sandbox').textContent(), section === '.derived-preview' ? /windows_sandbox/ : /seccomp/);
    }
    assert.match(await page.locator('.derived-preview').textContent(), /C:\\private\\demo/);
    // Labels follow the evidence stage, including a hook report with no inputs.
    await page.route('**/custom-header/preview', async route => {
      const response = await route.fetch(), body = await response.json();
      const prediction = body.derived_fields.fields.find(field => field.name === 'sandbox' && field.location === 'header');
      prediction.input = { state:'absent' }; prediction.value = { state:'absent' };
      for (const field of body.last_plugin_rewrite.fields) { delete field.input; field.value = { state:'absent' }; }
      body.reference.derived_fields.fields.find(field => field.name === 'sandbox' && field.location === 'header').value = { state:'absent' };
      await route.fulfill({ response, json:body });
    });
    await refreshed();
    await page.waitForFunction(() => document.querySelector('.derived-preview [data-field="sandbox"][data-location="header"]')?.textContent.includes('预计不包含'));
    assert.match(await page.locator('.derived-preview [data-field="sandbox"][data-location="header"]').textContent(), /输入未包含/);
    assert.match(await derivedValue('.derived-plugin', 'header', 'sandbox').textContent(), /插件输出未包含/);
    assert.deepEqual(await page.locator('.derived-plugin th').allTextContents(), ['派生字段 / 位置', '插件处理结果']);
    assert.match(await derivedValue('.derived-reference', 'header', 'sandbox').textContent(), /日志未记录/);
    assert.doesNotMatch(await page.locator('#detail').textContent(), /实发记录|未发送/);
    await page.unroute('**/custom-header/preview');
    await refreshed();
    await page.waitForFunction(() => document.querySelector('.derived-preview [data-field="sandbox"][data-location="header"]')?.textContent.includes('windows_sandbox'));
    assert.equal(await page.locator('input[id*="sandbox"], textarea[id*="workspaces"]').count(), 0);
    // Editing the UA changes only the prediction; observed hook/log values stay Linux.
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.198.0 (Mac OS X; arm64)');
    await page.waitForFunction(() => document.querySelector('.derived-preview .derived-ua')?.textContent.includes('Mac OS X'));
    assert.match(await derivedValue('.derived-preview', 'header', 'workspaces').textContent(), /\/Users\/developer\/Documents\/demo/);
    assert.match(await derivedValue('.derived-preview', 'body', 'sandbox').textContent(), /seatbelt/);
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.198.0 (Windows 11; x86_64)');
    await page.waitForFunction(() => document.querySelector('.derived-preview .derived-ua')?.textContent.includes('Windows 11'));
    assert.match(await derivedValue('.derived-preview', 'header', 'workspaces').textContent(), /C:\\Users\\developer\\Documents\\demo/);
    assert.doesNotMatch(await page.locator('#detail').textContent(), /sandbox_mode/);
    assert.match(await derivedValue('.derived-plugin', 'header', 'workspaces').textContent(), /\/home\/developer\/Documents\/demo/);
    assert.match(await derivedValue('.derived-reference', 'header', 'workspaces').textContent(), /\/home\/developer\/Documents\/demo/);
    await page.setViewportSize({ width:390, height:844 });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, 'derived fields overflow mobile page');
    await page.screenshot({ path:'/tmp/custom-header-derived-mobile.png', fullPage:true });
    await page.setViewportSize({ width:1440, height:1100 });
    await page.screenshot({ path:'/tmp/custom-header-derived-desktop.png', fullPage:true });
    // Many long paths scroll within their cell and remain inert text.
    await page.route('**/custom-header/preview', async route => {
      const response = await route.fetch(), body = await response.json();
      const field = body.derived_fields.fields.find(field => field.name === 'workspaces' && field.location === 'header');
      field.input.paths = Array.from({ length:24 }, (_, i) => `/private/${'nested/'.repeat(70)}<img src=x>/${i}`);
      field.value.paths = field.input.paths.map((_, i) => `C:\\Users\\developer\\Documents\\project-${i}`);
      field.path_mappings = field.input.paths.map((from, i) => ({ from, to:field.value.paths[i] }));
      await route.fulfill({ response, json:body });
    });
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.198.1 (Windows 11; x86_64)');
    await page.waitForFunction(() => document.querySelectorAll('.derived-preview .workspace-paths li').length >= 48);
    const longPaths = derivedValue('.derived-preview', 'header', 'workspaces').locator('.workspace-paths');
    assert.equal(await longPaths.evaluate(node => node.scrollHeight > node.clientHeight && node.clientHeight <= 240), true);
    assert.equal(await page.locator('.derived-preview img').count(), 0);
    await page.setViewportSize({ width:390, height:844 });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, 'long paths overflow mobile page');
    await page.setViewportSize({ width:1440, height:1100 });
    await page.unroute('**/custom-header/preview');

    // Discard cancellation protects the draft, then channel switches retain both drafts.
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.199.0 (Linux; x86_64)');
    acceptDiscard = false;
    await page.locator('.record').nth(1).click();
    assert.equal(await page.locator('#field-user-agent').inputValue(), 'codex_cli_rs/0.199.0 (Linux; x86_64)');
    assert.ok(dialogs > 0); acceptDiscard = true;
    await page.locator('#tab-claude').click();
    await page.locator('#field-user-agent').fill('claude-cli/9.8.7');
    await page.locator('#tab-codex').click();
    assert.equal(await page.locator('#field-user-agent').inputValue(), 'codex_cli_rs/0.199.0 (Linux; x86_64)');
    await page.locator('#field-installation_id').fill('ui-edited-installation');

    // Timer-driven refresh preserves the exact input DOM node, caret and text.
    await page.locator('#field-user-agent').focus();
    await page.evaluate(() => {
      window.focusedEditor = document.querySelector('#field-user-agent');
      window.focusedEditor.setSelectionRange(6, 10);
    });
    const refreshRequest = page.waitForRequest(r => r.url().endsWith('/custom-header/status'));
    await page.clock.fastForward(16000);
    await refreshRequest; await ready();
    assert.deepEqual(await page.evaluate(() => [
      document.activeElement === window.focusedEditor,
      document.querySelector('#field-user-agent') === window.focusedEditor,
      window.focusedEditor.selectionStart, window.focusedEditor.selectionEnd
    ]), [true, true, 6, 10]);
    assert.equal(await page.locator('#field-user-agent').inputValue(), 'codex_cli_rs/0.199.0 (Linux; x86_64)');

    // An old preview must not replace results for a newer edit.
    let releasePreview, markStarted, intercepted = false;
    const gate = new Promise(resolve => { releasePreview = resolve; });
    const started = new Promise(resolve => { markStarted = resolve; });
    await page.route('**/custom-header/preview', async route => {
      if (route.request().postDataJSON()?.headers?.['User-Agent'] !== 'codex_cli_rs/0.201.0 (Linux; x86_64)' || intercepted) { await route.continue(); return; }
      intercepted = true;
      const response = await route.fetch(), body = await response.json();
      body.rows[0].final = { state:'value', value:'STALE_PREVIEW_MARKER' };
      markStarted(); await gate; await route.fulfill({ response, json:body });
    });
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.201.0 (Linux; x86_64)');
    await started;
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.202.0 (Linux; x86_64)');
    await page.locator('#detail .configuration-comparison').waitFor();
    const delayedResponse = page.waitForResponse(r => r.url().endsWith('/custom-header/preview') && r.request().postDataJSON()?.headers?.['User-Agent']?.includes('0.201.0'));
    releasePreview(); await (await delayedResponse).finished();
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    assert.equal((await page.locator('#detail').textContent()).includes('STALE_PREVIEW_MARKER'), false);
    await page.unroute('**/custom-header/preview');

    // Failed saves retain the draft, while successful edits leave collected history intact.
    await page.route('**/custom-header/apply', route => route.fulfill({ status:500, contentType:'application/json', body:JSON.stringify({ error:{ message:'fixture save failure' } }) }));
    await page.locator('#apply').click();
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('fixture save failure'));
    assert.equal(await page.locator('#field-user-agent').inputValue(), 'codex_cli_rs/0.202.0 (Linux; x86_64)');
    assert.match(await page.locator('#draft-state').textContent(), /未保存/);
    await page.unroute('**/custom-header/apply');
    let releaseStatus, statusStarted;
    const statusGate = new Promise(resolve => { releaseStatus = resolve; });
    const statusPending = new Promise(resolve => { statusStarted = resolve; });
    await page.route('**/custom-header/status', async route => {
      const response = await route.fetch(); statusStarted(); await statusGate;
      await route.fulfill({ response });
    });
    const saving = saved(); await statusPending;
    assert.equal(await page.locator('#field-user-agent').isDisabled(), true, 'post-save refresh must keep the form frozen');
    assert.equal(await page.locator('#tab-claude').isDisabled(), true);
    releaseStatus(); await saving; await page.unroute('**/custom-header/status');
    assert.equal(await nativeUA().textContent(), builtinUA);
    let current = (await status()).applied.codex;
    assert.equal(current.source.kind, 'edited');
    assert.equal(current.source.record_id, selectedID);
    assert.equal(current.record.turn_metadata.installation_id, 'ui-edited-installation');
    const collected = await page.evaluate(async id => (await window.customHeaderAPI('records')).records.find(r => r.id === id), selectedID);
    assert.deepEqual(collected.headers, original.headers);

    // Incomplete edits remain drafts; only complete or empty identities save.
    await page.locator('#clear-draft').click();
    await page.locator('#field-user-agent').fill('codex_vscode/0.203.0 (Linux; x86_64)');
    await page.locator('#field-installation_id').fill('ui-manual-installation');
    assert.equal(await page.locator('#apply').isDisabled(), true);
    assert.match(await page.locator('#field-help').textContent(), /缺少.*Originator/);
    assert.equal((await status()).applied.codex.record.turn_metadata.installation_id, 'ui-edited-installation');
    await refreshed();
    assert.equal(await page.locator('#field-installation_id').inputValue(), 'ui-manual-installation');
    await page.locator('#field-originator').fill('codex_vscode');
    await page.locator('#field-x-codex-beta-features').fill('multi_agent');
    await saved();
    current = (await status()).applied.codex;
    assert.equal(current.source.kind, 'manual'); assert.equal(current.record.caller_id, '');
    assert.equal(current.record.headers.Originator, 'codex_vscode');
    await page.locator('#field-user-agent').fill('');
    assert.equal(await page.locator('#apply').isDisabled(), true);
    assert.equal((await status()).applied.codex.record.headers['User-Agent'], 'codex_vscode/0.203.0 (Linux; x86_64)');
    await page.locator('#clear-draft').click();
    await page.locator('#field-timezone').fill('Asia/Shanghai');
    await saved();
    assert.equal((await status()).applied.codex, undefined);
    assert.equal(await page.locator('#active-state').textContent(), '未启用');
    assert.equal(await nativeUA().textContent(), builtinUA);
    assert.equal(await page.locator('#field-timezone').inputValue(), '');
    await page.locator('.record').first().click();
    await page.locator('#field-timezone').fill('Asia/Shanghai');
    await saved();
    assert.equal((await status()).applied.codex.record.timezone, 'Asia/Shanghai');
    await refreshed();
    assert.equal(await page.locator('#field-timezone').inputValue(), 'Asia/Shanghai');
    await page.waitForFunction(() => document.querySelector('.timezone-preview')?.textContent.includes('Asia/Shanghai'));
    assert.match(await page.locator('.timezone-preview [data-field=current_date]').textContent(), /\d{4}-\d{2}-\d{2}/);
    await page.locator('#field-timezone').fill('Local');
    await page.locator('#apply').click();
    await page.waitForFunction(() => document.querySelector('#notice').classList.contains('error'));
    assert.equal((await status()).applied.codex.record.timezone, 'Asia/Shanghai');
    assert.equal(await page.locator('#field-timezone').inputValue(), 'Local');
    await page.locator('#field-timezone').fill('');
    await saved();
    assert.ok((await status()).applied.codex);
    assert.equal((await status()).applied.codex.record.timezone, undefined);
    await page.locator('#disable').click();
    await page.waitForFunction(() => document.querySelector('#active-state').textContent === '未启用');
    await ready();
    assert.equal((await status()).applied.codex, undefined);
    await page.locator('.record').first().click(); await saved();

    // Advisory version notices remain visible without blocking editing/applying.
    await page.locator('#detail .configuration-comparison').waitFor();
    const originalVersionWarnings = await page.locator('#detail .version-warning').allTextContents();
    const versionWarning = '当前 CPA 为 v9.0.0；插件继续使用基于 v8.1.31 的内置参数与规则。';
    const logWarning = '此日志来自 CPA v9.0.0；沿用基于 v8.1.31 的日志解析规则。';
    await page.evaluate(({ versionWarning, logWarning }) => {
      const api = window.customHeaderAPI;
      window.customHeaderAPI = async (path, payload) => {
        const result = await api(path, payload);
        if (path === 'preview') { result.version_warning = versionWarning; result.reference.version_warning = logWarning; }
        if (path === 'apply') result.version_warning = versionWarning;
        return result;
      };
      window.restoreVersionFixture = () => { window.customHeaderAPI = api; };
    }, { versionWarning, logWarning });
    await refreshed(); await page.locator('#detail > .version-warning').waitFor();
    assert.match(await page.locator('#detail .reference').textContent(), /日志来自 CPA v9/);
    await saved(); assert.match(await page.locator('#notice').textContent(), /v9.0.0/);
    await page.evaluate(() => window.restoreVersionFixture());
    await refreshed(); await page.locator('#detail .configuration-comparison').waitFor();
    assert.deepEqual(await page.locator('#detail .version-warning').allTextContents(), originalVersionWarnings);

    // Non-empty Codex native header-defaults show a warning and require confirmation before deletion.
    const nativeWarning = 'oauth.providers.codex.header-defaults.user-agent 非空，应用快照会删除 oauth.providers.codex.header-defaults.user-agent。';
    await page.evaluate(nativeWarning => {
      const api = window.customHeaderAPI;
      window.customHeaderAPI = async (path, payload) => {
        const result = await api(path, payload);
        if (path === 'preview') result.native_warnings = [nativeWarning];
        return result;
      };
      window.restoreNativeWarningFixture = () => { window.customHeaderAPI = api; };
    }, nativeWarning);
    await page.locator('#field-user-agent').fill('codex_cli_rs/0.199.0 (Linux; x86_64)');
    await page.waitForFunction(() => document.querySelector('#detail')?.textContent.includes('非空，应用快照会删除'));
    acceptDiscard = false;
    await page.locator('#apply').click();
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('已取消应用'));
    acceptDiscard = true;
    await page.locator('#apply').click();
    await page.waitForFunction(() => /配置已保存|已停用 (Codex|Claude)/.test(document.querySelector('#notice').textContent));
    await ready();
    await page.evaluate(() => window.restoreNativeWarningFixture());
    await refreshed(); await page.locator('#detail .configuration-comparison').waitFor();

    // Narrow layouts scroll the comparison table, not the page.
    await page.setViewportSize({ width:390, height:844 });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, 'mobile layout overflows');
    await page.screenshot({ path:process.env.UI_MOBILE_SCREENSHOT || '/tmp/custom-header-ui-mobile.png', fullPage:true });
    await page.setViewportSize({ width:1440, height:1100 });
    await page.locator('#comparison > summary').click();
    await page.screenshot({ path:process.env.UI_SCREENSHOT || '/tmp/custom-header-ui.png', fullPage:true });
    await page.emulateMedia({ colorScheme:'dark' });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
    await page.emulateMedia({ colorScheme:'light' });
    assert.deepEqual(errors, []);
    // Both initial reads must fall back when an iframe parent has no bridge.
    const fallbackParent = await context.newPage();
    try {
      await fallbackParent.route(`${base}/no-bridge-fixture`, route => route.fulfill({
        contentType:'text/html', body:'<!doctype html><iframe style="width:1200px;height:900px" src="/v0/resource/plugins/custom-header/settings"></iframe>',
      }));
      await fallbackParent.goto(`${base}/no-bridge-fixture`);
      const fallbackFrame = fallbackParent.frameLocator('iframe');
      await fallbackFrame.locator('.record').first().waitFor({ timeout:10000 });
      assert.ok(Number(await fallbackFrame.locator('#count').textContent()) >= 1);
      assert.match(await fallbackFrame.locator('#notice').textContent(), /已刷新/);
    } finally { await fallbackParent.close(); }
    // A separate context has no saved credentials: the parent relays management
    // calls just as CPAMP does, without returning the key to the iframe.
    const bridgeContext = await browser.newContext();
    try {
      const parent = await bridgeContext.newPage();
      await parent.route(`${base}/cpamp-fixture`, route => route.fulfill({ contentType:'text/html', body:`<!doctype html><iframe style="width:1200px;height:900px" src="/v0/resource/plugins/custom-header/settings"></iframe><script>
        window.bridgeCalls = 0;
        addEventListener('message', async event => {
          const data = event.data;
          if (event.source !== document.querySelector('iframe').contentWindow || event.origin !== location.origin || data?.type !== 'cpamp:plugin-api-request' || !data.path.startsWith('/v0/management/custom-header/')) return;
          window.bridgeCalls++;
          // A status response can outlast the initial bridge probe.
          if (data.path.endsWith('/status')) await new Promise(resolve => setTimeout(resolve, 2500));
          const response = await fetch(data.path, { method:data.method, body:data.body, headers:{'Authorization':'Bearer ' + ${JSON.stringify(key)}, 'Content-Type':'application/json'} });
          event.source.postMessage({type:'cpamp:plugin-api-response',id:data.id,status:response.status,data:await response.json()}, location.origin);
        });
      </script>` }));
      await parent.goto(`${base}/cpamp-fixture`);
      const frame = parent.frameLocator('iframe');
      await frame.locator('.record').first().waitFor({ timeout:10000 });
      assert.match(await frame.locator('#notice').textContent(), /已刷新/);
      await frame.locator('.record').first().click();
      await frame.locator('#apply').click();
      await parent.waitForFunction(() => window.bridgeCalls >= 5);
      await frame.locator('#notice').filter({ hasText:'配置已保存' }).waitFor();
      assert.equal(await parent.frames()[1].evaluate(() => localStorage.getItem('cli-proxy-auth')), null);
    } finally { await bridgeContext.close(); }
    // Bulk deletion is confined to the selected channel; provenance stays editable.
    await page.locator('#tab-codex').click();
    const count = await page.locator('.record').count();
    await page.locator('#select-all').check();
    assert.equal(await page.locator('#delete-selected').textContent(), '删除选中（' + count + '）');
    await page.locator('#tab-claude').click();
    assert.match(await page.locator('#delete-selected').textContent(), /（0）/);
    assert.equal(await page.locator('#field-user-agent').inputValue(), 'claude-cli/9.8.7');
    await page.locator('#reset-draft').click();
    await page.locator('#tab-codex').click();
    await page.locator('#select-all').check();
    await page.locator('#delete-selected').click();
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('已删除采集记录'));
    assert.equal(await page.locator('.record').count(), 0);
    assert.ok((await status()).applied.codex);
    assert.match(await page.locator('#draft-source').textContent(), /历史已移除/);
    await page.locator('#field-originator').fill('ui-after-source-deletion');
    await saved();
    assert.equal((await status()).applied.codex.record.headers.Originator, 'ui-after-source-deletion');
    const deletedPreview = await page.evaluate(() => window.customHeaderAPI('preview?applied_family=codex'));
    assert.ok(deletedPreview.rows.length > 0);
    // Clearing Claude is draft-only until saving, then restores and disables.
    await page.locator('#tab-claude').click();
    await page.locator('#field-user-agent').fill('claude-cli/9.9.9');
    await saved();
    assert.ok((await status()).applied.claude);
    assert.doesNotMatch(await page.locator('#active-meta').textContent(), /已生效|自动规则生效/);
    await page.locator('#clear-draft').click();
    assert.equal(await page.locator('#apply').textContent(), '保存并停用 Claude');
    assert.ok((await status()).applied.claude);
    await saved();
    assert.equal((await status()).applied.claude, undefined);
    assert.equal(await page.locator('#active-state').textContent(), '未启用');
    assert.equal(await page.locator('#reset-draft').textContent(), '载入已保存配置');
    assert.deepEqual(errors, []);
    console.log('PASS: grouped Codex identity, incomplete draft protection, clearing disables all rules, timezone edit/preview/validation/clear, derived fields, live UA predictions, observed/log values, full/long paths, grouped history, editable snapshots, draft/focus protection, preview races, failed saves, version notices, source deletion, mobile/dark layout, iframe fallback and bridge');
  } finally { await context.close(); await browser.close(); }
})().catch(error => { console.error(error.stack || error.message); process.exitCode = 1; });
