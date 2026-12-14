import assert from 'node:assert/strict';
import { randomBytes, randomUUID } from 'node:crypto';
import { mkdir, stat, writeFile } from 'node:fs/promises';
import { dirname, isAbsolute, join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';

// Release smoke only: scripts/check.ps1 -Standalone owns provisioning/cleanup.
// Never persist auth bodies, cookies, headers, traces, HAR or signed media URLs.
const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../..');
const artifactDir = resolve(process.env.STUDIO_SMOKE_ARTIFACT_DIR ?? join(repoRoot, '.cache/standalone-smoke/current'));
const fixtureDir = resolve(process.env.STUDIO_SMOKE_FIXTURE_DIR ?? join(artifactDir, 'fixtures'));
const base = new URL(process.env.STUDIO_SMOKE_BASE_URL ?? 'http://127.0.0.1:8080');
const s3 = new URL(process.env.STUDIO_SMOKE_S3_ORIGIN ?? 'http://127.0.0.1:19002');
const started = performance.now();
const summary = { schema: 'studio_standalone_browser_smoke_v1', status: 'running', started_at: new Date().toISOString(), assertions: [], steps: [], requests: [], console_errors: [], page_errors: [], request_failures: [], blocked_requests: [], sse: {}, screenshots: [] };
let browser;
let context;
let page;
let currentStep = 'preflight';
const secrets = new Set();

function redact(value) {
  let text = String(value);
  for (const secret of secrets) if (secret) text = text.split(secret).join('[redacted]');
  return text.replace(/https?:\/\/[^\s<>"']+/gi, (raw) => {
    try { const url = new URL(raw); return `${url.pathname}${url.search ? '?[redacted]' : ''}`; } catch { return '[redacted-url]'; }
  }).replace(/(?:csrf_token|bearer_token|studio_session|x-amz-signature)\s*[:=]\s*[^\s,}]+/gi, '[redacted-secret]');
}
function check(name, condition, details) {
  summary.assertions.push({ name, passed: Boolean(condition), ...(details ? { details } : {}) });
  assert.ok(condition, name);
}
async function step(name, run) {
  currentStep = name;
  const begin = performance.now();
  process.stdout.write(`[standalone-browser] ${name}\n`);
  try { await run(); summary.steps.push({ name, passed: true, elapsed_ms: Math.round(performance.now() - begin) }); }
  catch (error) { summary.steps.push({ name, passed: false, elapsed_ms: Math.round(performance.now() - begin) }); throw error; }
}
function localPath(path) {
  const rel = relative(repoRoot, path);
  return rel && !rel.startsWith('..') && !isAbsolute(rel);
}
function endpoint(url) {
  const parsed = new URL(url);
  return { origin: parsed.origin, path: parsed.pathname };
}
async function screenshot(name, target = page) {
  const file = `${name}.png`;
  await target.screenshot({ path: join(artifactDir, file), fullPage: true, animations: 'disabled' });
  summary.screenshots.push(file);
}
async function instrument(target) {
  target.on('pageerror', (error) => summary.page_errors.push({ page: target === page ? 'main' : 'second', message: redact(error.message) }));
  target.on('console', (message) => {
    if (message.type() === 'error') summary.console_errors.push({ message: redact(message.text()) });
  });
}
async function waitSse(target, type, ids = {}) {
  await target.waitForFunction(({ type, ids }) => window.__studioSmoke.events.some((event) => event.type === type && Object.entries(ids).every(([key, value]) => event[key] === value)), { type, ids }, { timeout: 120_000 });
}
async function auditSse(target) {
  return target.evaluate(() => structuredClone(window.__studioSmoke));
}
async function waitResponse(path, method, action, target = page) {
  const responsePromise = target.waitForResponse((response) => new URL(response.url()).origin === base.origin && new URL(response.url()).pathname === path && response.request().method() === method);
  const [response] = await Promise.all([responsePromise, Promise.resolve().then(action)]);
  check(`${method} ${path.replace(/[0-9a-f]{8}-[0-9a-f-]{27,}/g, ':id')} succeeds`, response.ok(), { status: response.status() });
  return response;
}
async function browserApi(path, method = 'GET', body) {
  assert.ok(path.startsWith('/api/v1/projects/'), 'fixture API is project-scoped');
  const result = await page.evaluate(async ({ path, method, body }) => {
    const me = await fetch('/api/v1/auth/me', { credentials: 'include', cache: 'no-store' });
    if (!me.ok) return { status: me.status, body: null };
    const { csrf_token } = await me.json();
    const response = await fetch(path, { method, credentials: 'include', headers: { 'Content-Type': 'application/json', ...(method === 'GET' ? {} : { 'X-CSRF-Token': csrf_token }) }, ...(body === undefined ? {} : { body: JSON.stringify(body) }) });
    return { status: response.status, body: response.status === 204 ? null : await response.json() };
  }, { path, method, body });
  assert.ok(result.status >= 200 && result.status < 300, `fixture ${method} ${path.replace(/[0-9a-f]{8}-[0-9a-f-]{27,}/g, ':id')} returned HTTP ${result.status}`);
  return result.body;
}
async function assertNoStoredCsrf(target) {
  const clean = await target.evaluate(async () => {
    const response = await fetch('/api/v1/auth/me', { credentials: 'include', cache: 'no-store' });
    if (!response.ok) return false;
    const { csrf_token: token } = await response.json();
    const entries = [...Object.entries(localStorage), ...Object.entries(sessionStorage)];
    return Boolean(token) && !entries.some(([key, value]) => /csrf/i.test(key) || value.includes(token));
  });
  check('CSRF remains absent from localStorage/sessionStorage', clean);
}
function shotArticle(shot) {
  return page.getByRole('article').filter({ has: page.getByLabel(`${shot.shot_key} 標題`, { exact: true }) });
}
async function playVideo(locator, name) {
  await locator.waitFor({ state: 'visible', timeout: 120_000 });
  await locator.evaluate(async (video) => { video.muted = true; video.currentTime = 0; await video.play(); });
  await page.waitForFunction((video) => !video.error && video.readyState >= 3 && video.currentTime > 0.15, await locator.elementHandle(), { timeout: 30_000 });
  const state = await locator.evaluate((video) => ({ readyState: video.readyState, duration: video.duration, currentTime: video.currentTime, width: video.videoWidth, height: video.videoHeight, error: video.error?.code ?? null, origin: new URL(video.currentSrc).origin }));
  check(name, state.width > 0 && state.height > 0 && state.error === null && state.currentTime > 0.15 && state.origin === s3.origin, state);
  await locator.evaluate((video) => video.pause());
  return state;
}

try {
  assert.equal(process.env.STUDIO_NO_SPEND, '1', 'release smoke requires STUDIO_NO_SPEND=1');
  assert.ok(localPath(artifactDir) && localPath(fixtureDir), 'smoke artifacts/fixtures must stay in this repository');
  assert.ok(['127.0.0.1', 'localhost'].includes(base.hostname) && ['127.0.0.1', 'localhost'].includes(s3.hostname), 'smoke origins must be loopback');
  assert.equal(base.protocol, 'http:');
  assert.equal(s3.protocol, 'http:');
  await mkdir(artifactDir, { recursive: true });
  for (const file of ['video.mp4', 'voice.wav', 'sfx.wav', 'overlay.png']) {
    const info = await stat(join(fixtureDir, file));
    assert.ok(info.isFile() && info.size > 0 && info.size <= 200 * 1024 * 1024, `fixture ${file} is bounded and present`);
  }
  browser = await chromium.launch({ channel: 'chrome', headless: true, args: ['--disable-background-networking', '--disable-component-update', '--disable-sync', '--no-default-browser-check', '--metrics-recording-only'] });
  summary.browser = { channel: 'chrome', version: browser.version(), headless: true };
  context = await browser.newContext({ viewport: { width: 1440, height: 1100 }, reducedMotion: 'reduce', acceptDownloads: false, serviceWorkers: 'block' });
  context.setDefaultTimeout(30_000);
  await context.route('**/*', async (route) => {
    const { origin, path } = endpoint(route.request().url());
    if (origin === base.origin || origin === s3.origin) await route.continue();
    else { summary.blocked_requests.push({ origin, path }); await route.abort('blockedbyclient'); }
  });
  context.on('request', (request) => {
    const { origin, path } = endpoint(request.url());
    const method = request.method();
    const token = request.headers()['x-csrf-token'];
    if (token) secrets.add(token);
    const has_csrf_header = Boolean(token);
    summary.requests.push({ origin, path, method, has_csrf_header });
  });
  context.on('response', (response) => {
    const { origin, path } = endpoint(response.url());
    const method = response.request().method();
    const record = summary.requests.findLast((request) => request.origin === origin && request.path === path && request.method === method && request.status === undefined);
    if (record) { record.status = response.status(); if (path === '/api/v1/events/stream') { record.content_type = response.headers()['content-type']; record.server = response.headers().server; } }
  });
  context.on('requestfailed', (request) => {
    const { origin, path } = endpoint(request.url());
    summary.request_failures.push({ origin, path, error: redact(request.failure()?.errorText ?? 'request failed') });
  });
  await context.addInitScript(() => {
    const audit = { sources: [], events: [] };
    window.__studioSmoke = audit;
    const NativeSource = window.EventSource;
    window.EventSource = class extends NativeSource {
      constructor(url, options) {
        super(url, options);
        const resolved = new URL(url, location.href);
        const source = { origin: resolved.origin, path: resolved.pathname, closed: false, state: this.readyState };
        audit.sources.push(source);
        this.addEventListener('open', () => { source.state = this.readyState; });
        this.addEventListener('error', () => { source.state = this.readyState; });
        for (const type of ['connected', 'project.take_queued', 'project.job_progress', 'project.take_ready', 'project.compose_queued', 'project.compose_ready', 'project.job_failed', 'session_revoked', 'session_expired', 'reconnect']) {
          this.addEventListener(type, (event) => {
            let data = {};
            try { data = JSON.parse(event.data); } catch { /* no raw payload retention */ }
            const record = { type };
            for (const key of ['workspace_id', 'project_id', 'shot_id', 'take_id', 'job_id']) {
              if (typeof data[key] === 'string' && /^[0-9a-f-]{36}$/i.test(data[key])) record[key] = data[key];
            }
            audit.events.push(record);
            if (audit.events.length > 200) audit.events.shift();
          });
        }
        const nativeClose = this.close.bind(this);
        this.close = () => { source.closed = true; source.state = NativeSource.CLOSED; nativeClose(); };
      }
    };
  });
  page = await context.newPage();
  await instrument(page);
  const suffix = randomUUID().slice(0, 12);
  const email = `smoke-${suffix}@studio.local`;
  const password = `Smoke-${randomBytes(18).toString('hex')}!`;
  secrets.add(password);
  let project;
  let shots;
  const assets = {};

  await step('UI register and login through deployed Nginx', async () => {
    await page.goto(base.href, { waitUntil: 'domcontentloaded' });
    await page.getByRole('button', { name: '登入 / 註冊工作室', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: '進入 Studio Hub 創作工作台' });
    await dialog.getByRole('button', { name: '建立新工作空間', exact: true }).click();
    await dialog.locator('#auth-email').fill(email);
    await dialog.locator('#auth-password').fill(password);
    await dialog.locator('#auth-display-name').fill('Standalone Smoke');
    await dialog.locator('#auth-workspace-name').fill(`Smoke ${suffix}`);
    await waitResponse('/api/v1/auth/login', 'POST', () => dialog.getByRole('button', { name: '註冊並立即進入工作室', exact: true }).click());
    await page.getByRole('button', { name: '登出工作階段', exact: true }).waitFor();
    await page.getByText('網頁扣點憑證與 CSRF 就緒', { exact: true }).waitFor();
    const cookies = await context.cookies(base.href);
    const session = cookies.find((cookie) => cookie.name === 'studio_session');
    check('login establishes an HttpOnly SameSite=Lax session', Boolean(session?.httpOnly && session.sameSite === 'Lax'));
    check('HttpOnly session is hidden from document.cookie', await page.evaluate(() => !document.cookie.includes('studio_session=')));
    check('Chrome supports the deployed H264/AAC media', await page.evaluate(() => Boolean(document.createElement('video').canPlayType('video/mp4; codecs="avc1.42E01E, mp4a.40.2"'))));
    await waitSse(page, 'connected');
    await assertNoStoredCsrf(page);
    await screenshot('01-authenticated');
  });

  await step('UI project creation and F5 first document write recovers CSRF', async () => {
    await page.getByRole('button', { name: '專案與剪輯台', exact: true }).click();
    await page.getByRole('button', { name: '新增獨立專案', exact: true }).click();
    const dialog = page.getByRole('dialog', { name: '新增獨立短片專案（選擇鬆耦合片型包）' });
    await dialog.getByRole('button', { name: /四格廣告短片包/ }).click();
    await dialog.getByRole('button', { name: '16:9', exact: true }).click();
    await dialog.getByLabel('專案名稱', { exact: true }).fill(`Smoke ${suffix}`);
    const response = await waitResponse('/api/v1/projects', 'POST', () => dialog.getByRole('button', { name: '建立專案', exact: true }).click());
    project = (await response.json()).project;
    summary.project_id = project.id;
    await page.getByRole('heading', { name: project.title, exact: true }).waitFor();
    const meResponsePromise = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/v1/auth/me' && r.ok());
    const [meResponse] = await Promise.all([meResponsePromise, page.reload({ waitUntil: 'domcontentloaded' })]);
    const me = await meResponse.json();
    secrets.add(me.csrf_token);
    check('F5 cookie me returns memory CSRF with no-store', Boolean(me.csrf_token) && /no-store/i.test(meResponse.headers()['cache-control'] ?? ''));
    await page.getByText('網頁扣點憑證與 CSRF 就緒', { exact: true }).waitFor();
    const before = summary.requests.length;
    await page.getByRole('button', { name: '專案與剪輯台', exact: true }).click();
    await page.getByRole('tab', { name: /四格企劃文案/ }).click();
    const content = `# Standalone F5 ${suffix}\n\nFirst write after reload uses recovered CSRF.`;
    await page.locator('#doc-editor-brief').fill(content);
    const saved = await waitResponse(`/api/v1/projects/${project.id}/docs/brief`, 'PUT', () => page.getByRole('button', { name: '儲存新版本', exact: true }).click());
    const written = await saved.json();
    const header = await saved.request().headerValue('x-csrf-token');
    check('first post-F5 mutation carries the recovered CSRF token', header === me.csrf_token && written.doc.content_md === content);
    const writes = summary.requests.slice(before).filter((r) => !['GET', 'HEAD', 'OPTIONS'].includes(r.method));
    check('document save is the first post-F5 mutation', writes.length === 1 && writes[0].path.endsWith('/docs/brief') && writes[0].has_csrf_header);
    await assertNoStoredCsrf(page);
    await screenshot('02-f5-document-saved');
  });

  await step('browser fixture setup for missing four-track UI controls', async () => {
    const existing = await browserApi(`/api/v1/projects/${project.id}`);
    for (const shot of existing.shots) await browserApi(`/api/v1/projects/${project.id}/shots/${shot.id}`, 'DELETE');
    const definitions = [
      { shot_key: 'SMOKE_VIDEO', title: 'Smoke video', track: 'video', sort_order: 10, duration_ms: 3000, params: { start_ms: 0, volume: 0 } },
      { shot_key: 'SMOKE_VOICE', title: 'Smoke voice', track: 'voice', sort_order: 20, duration_ms: 1000, params: { start_ms: 500, volume: 0.5 } },
      { shot_key: 'SMOKE_SFX', title: 'Smoke sfx', track: 'sfx', sort_order: 30, duration_ms: 500, params: { start_ms: 1500, volume: 0.5 } },
      { shot_key: 'SMOKE_OVERLAY', title: 'Smoke overlay', track: 'overlay', sort_order: 40, duration_ms: 1000, params: { start_ms: 1000, position: 'top-left', opacity: 1 } },
    ];
    shots = [];
    for (const definition of definitions) shots.push(await browserApi(`/api/v1/projects/${project.id}/shots`, 'POST', { ...definition, capability: 'studio.card', provider: 'builtin_studio', prompt: 'Standalone local smoke', narration: '' }));
    summary.fixture_tracks = definitions;
    check('fixture setup creates exactly four supported tracks', shots.length === 4);
  });

  await step('UI built-in dispatch produces a genuine Nginx SSE take_ready', async () => {
    const builtin = await browserApi(`/api/v1/projects/${project.id}/shots`, 'POST', { shot_key: 'SMOKE_BUILTIN', title: 'Smoke built-in', track: 'video', sort_order: 50, duration_ms: 1000, capability: 'studio.card', provider: 'builtin_studio', prompt: 'Local renderer smoke', narration: 'Offline' });
    await page.getByRole('button', { name: '素材資產庫', exact: true }).click();
    await page.getByRole('button', { name: '專案與剪輯台', exact: true }).click();
    await page.getByRole('tab', { name: '分鏡與來源調度', exact: true }).click();
    const article = shotArticle(builtin);
    await article.waitFor();
    const response = await waitResponse(`/api/v1/projects/${project.id}/shots/${builtin.id}/takes`, 'POST', () => article.getByRole('button', { name: '生成新條 Take', exact: true }).click());
    const dispatched = await response.json();
    await waitSse(page, 'project.job_progress', { project_id: project.id, job_id: dispatched.job.id });
    await waitSse(page, 'project.take_ready', { project_id: project.id, take_id: dispatched.take.id });
    await article.getByText(/狀態：READY/).waitFor({ timeout: 120_000 });
    await playVideo(article.locator('video').first(), 'built-in take plays from the public S3 endpoint');
    const audit = await auditSse(page);
    summary.sse.take_ready = audit.events.find((e) => e.type === 'project.take_ready' && e.take_id === dispatched.take.id);
    summary.sse.take_progress = audit.events.filter((e) => e.type === 'project.job_progress' && e.job_id === dispatched.job.id);
    const progressIndex = audit.events.findIndex((e) => e.type === 'project.job_progress' && e.job_id === dispatched.job.id);
    const readyIndex = audit.events.findIndex((e) => e.type === 'project.take_ready' && e.take_id === dispatched.take.id);
    check('built-in job streams genuine progress before completion', progressIndex >= 0 && readyIndex > progressIndex, { progress_index: progressIndex, ready_index: readyIndex });
    check('take completion came through a same-origin native EventSource', audit.sources.some((s) => s.origin === base.origin && s.path === '/api/v1/events/stream') && Boolean(summary.sse.take_ready));
    await screenshot('03-built-in-take-ready');
    await browserApi(`/api/v1/projects/${project.id}/shots/${builtin.id}`, 'DELETE');
  });

  await step('UI direct multipart uploads verify four bounded assets', async () => {
    await page.getByRole('button', { name: '素材資產庫', exact: true }).click();
    for (const [track, file, kind] of [['video', 'video.mp4', '參考影片'], ['voice', 'voice.wav', '聲紋參考'], ['sfx', 'sfx.wav', '配樂音效'], ['overlay', 'overlay.png', '商品素材']]) {
      await page.getByRole('button', { name: kind, exact: true }).first().click();
      const initializedPromise = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/v1/assets/init' && r.request().method() === 'POST');
      const [initialized] = await Promise.all([initializedPromise, page.locator('#asset-file-input').setInputFiles(join(fixtureDir, file))]);
      check(`UI initializes ${track} upload`, initialized.ok());
      const init = await initialized.json();
      check(`${track} upload targets the host-reachable signed POST origin`, !init.deduplicated && new URL(init.upload_post.url).origin === s3.origin && init.upload_post.max_bytes > 0);
      await page.getByRole('article').filter({ has: page.getByRole('heading', { name: file, exact: true }) }).getByText('READY', { exact: true }).waitFor();
      assets[track] = init.asset.id;
      await page.locator('#asset-file-input').waitFor({ state: 'attached' });
    }
    const posts = summary.requests.filter((r) => r.origin === s3.origin && r.method === 'POST');
    check('all four uploads use actual direct storage POST without CSRF leakage', posts.length === 4 && posts.every((r) => !r.has_csrf_header && r.status >= 200 && r.status < 300));
    await screenshot('04-four-assets-ready');
  });

  await step('UI attaches all four tracks and plays the uploaded source', async () => {
    // The UI has no duration control. Preserve truthful 4s take metadata at
    // attachment, then restore the independent 3s target through fixture setup.
    await browserApi(`/api/v1/projects/${project.id}/shots/${shots[0].id}`, 'PATCH', { duration_ms: 4000 });
    await page.getByRole('button', { name: '專案與剪輯台', exact: true }).click();
    await page.getByRole('tab', { name: '分鏡與來源調度', exact: true }).click();
    for (const shot of shots) {
      const article = shotArticle(shot);
      await article.getByRole('button', { name: '掛載素材成 Take', exact: true }).click();
      const dialog = page.getByRole('dialog', { name: `掛載外部／本機素材至 ${shot.shot_key}`, exact: true });
      await dialog.locator('#attach-asset').selectOption(assets[shot.track]);
      await dialog.locator('#attach-prov').selectOption(shot.track === 'voice' ? 'local_tts' : 'local_upload');
      await dialog.locator('#attach-note').fill('Standalone smoke: actual uploaded media');
      await waitResponse(`/api/v1/projects/${project.id}/shots/${shot.id}/takes/attach`, 'POST', () => dialog.getByRole('button', { name: '掛載並套用為目前版本', exact: true }).click());
      await dialog.waitFor({ state: 'hidden' });
      await article.getByText('剪輯台採用中', { exact: true }).waitFor();
    }
    await playVideo(shotArticle(shots[0]).locator('video').first(), 'uploaded H264 source plays after UI attachment');
    await browserApi(`/api/v1/projects/${project.id}/shots/${shots[0].id}`, 'PATCH', { duration_ms: 3000 });
    await page.getByRole('button', { name: '素材資產庫', exact: true }).click();
    await page.getByRole('button', { name: '專案與剪輯台', exact: true }).click();
    await page.getByRole('tab', { name: '分鏡與來源調度', exact: true }).click();
    await shotArticle(shots[0]).waitFor();
    check('fixture target remains 3s while the uploaded source is 4s', (await browserApi(`/api/v1/projects/${project.id}`)).shots.some((shot) => shot.id === shots[0].id && shot.duration_ms === 3000 && shot.active_take.duration_ms === 4000));
    await screenshot('05-four-tracks-attached');
  });

  await step('UI composes four tracks, receives SSE and plays real master', async () => {
    await page.getByRole('tab', { name: '剪輯台與 0 點合片', exact: true }).click();
    await page.getByText(/預計總長 3.0 秒/).waitFor();
    const response = await waitResponse(`/api/v1/projects/${project.id}/compose`, 'POST', () => page.getByRole('button', { name: '0 點重新組合全片', exact: true }).click());
    const queued = await response.json();
    const jobId = queued.job?.id ?? queued.id;
    check('UI composition returns an identifiable queued job', typeof jobId === 'string');
    await waitSse(page, 'project.job_progress', { project_id: project.id, job_id: jobId });
    await waitSse(page, 'project.compose_ready', { project_id: project.id, ...(jobId ? { job_id: jobId } : {}) });
    await page.getByText('Master v1', { exact: true }).waitFor({ timeout: 120_000 });
    const master = page.getByRole('tabpanel').locator('video');
    summary.playback = await playVideo(master, 'four-track master advances currentTime in Chrome');
    const mediaUrl = await master.getAttribute('src');
    const manifestUrl = await page.getByRole('link', { name: '檢視來源清單與剪映骨架 JSON', exact: true }).getAttribute('href');
    assert.equal(new URL(mediaUrl).origin, s3.origin);
    assert.equal(new URL(manifestUrl).origin, s3.origin);
    const downloaded = await page.evaluate(async ({ mediaUrl, manifestUrl, expectedOrigin }) => {
      if ([mediaUrl, manifestUrl].some((url) => new URL(url).origin !== expectedOrigin)) throw new Error('unexpected artifact origin');
      const [media, manifest] = await Promise.all([fetch(mediaUrl, { credentials: 'omit', redirect: 'error' }), fetch(manifestUrl, { credentials: 'omit', redirect: 'error' })]);
      if (!media.ok || !manifest.ok) throw new Error('artifact fetch failed');
      const bytes = new Uint8Array(await media.arrayBuffer());
      if (bytes.length > 64 * 1024 * 1024) throw new Error('smoke artifact exceeds 64 MiB');
      return { bytes: Array.from(bytes), manifest: await manifest.json() };
    }, { mediaUrl, manifestUrl, expectedOrigin: s3.origin });
    const manifest = downloaded.manifest;
    check('manifest records measured three-second duration and four tracks', Math.abs(manifest.total_duration_ms - 3000) <= 100 && manifest.tracks.length === 4 && ['video', 'voice', 'sfx', 'overlay'].every((track) => manifest.tracks.filter((clip) => clip.track === track).length === 1));
    check('manifest is free from signed URLs and credentials', !/x-amz-signature|csrf_token|studio_session/i.test(JSON.stringify(manifest)));
    await writeFile(join(artifactDir, 'master.mp4'), Buffer.from(downloaded.bytes));
    await writeFile(join(artifactDir, 'manifest.json'), JSON.stringify(manifest, null, 2));
    const audit = await auditSse(page);
    summary.sse.compose_ready = audit.events.find((event) => event.type === 'project.compose_ready' && event.project_id === project.id);
    summary.sse.compose_progress = audit.events.filter((event) => event.type === 'project.job_progress' && event.job_id === jobId);
    const progressIndex = audit.events.findIndex((event) => event.type === 'project.job_progress' && event.job_id === jobId);
    const readyIndex = audit.events.findIndex((event) => event.type === 'project.compose_ready' && event.job_id === jobId);
    check('compose job streams genuine progress before completion', progressIndex >= 0 && readyIndex > progressIndex, { progress_index: progressIndex, ready_index: readyIndex });
    check('Nginx proxies a real text/event-stream response', summary.requests.some((r) => r.origin === base.origin && r.path === '/api/v1/events/stream' && r.status === 200 && r.content_type?.startsWith('text/event-stream') && /nginx/i.test(r.server ?? '')));
    await master.evaluate(async (video) => {
      video.pause();
      await new Promise((resolveSeek, rejectSeek) => {
        const timer = setTimeout(() => rejectSeek(new Error('master overlay frame seek timed out')), 10_000);
        video.addEventListener('seeked', () => { clearTimeout(timer); resolveSeek(); }, { once: true });
        video.currentTime = 1.2;
      });
      await new Promise(requestAnimationFrame);
      await new Promise(requestAnimationFrame);
    });
    check('master screenshot seeks to the visible overlay interval', await master.evaluate((video) => !video.seeking && video.readyState >= 2 && Math.abs(video.currentTime - 1.2) < 0.05));
    await screenshot('06-four-track-master-playing');
  });

  await step('UI cross-tab logout revokes SSE and survives reload', async () => {
    const second = await context.newPage();
    await instrument(second);
    await second.goto(base.href, { waitUntil: 'domcontentloaded' });
    await second.getByRole('button', { name: '登出工作階段', exact: true }).waitFor();
    await waitSse(second, 'connected');
    await waitResponse('/api/v1/auth/logout', 'POST', () => page.getByRole('button', { name: '登出工作階段', exact: true }).click());
    await page.getByRole('button', { name: '登出工作階段', exact: true }).waitFor({ state: 'hidden' });
    await second.getByRole('button', { name: '登出工作階段', exact: true }).waitFor({ state: 'hidden' });
    await second.getByRole('button', { name: '登入 / 註冊工作室', exact: true }).waitFor();
    await waitSse(second, 'session_revoked');
    const primaryAudit = await auditSse(page);
    const secondaryAudit = await auditSse(second);
    summary.sse.logout = { main_sources: primaryAudit.sources, second_sources: secondaryAudit.sources, second_terminal_events: secondaryAudit.events.filter((e) => ['session_revoked', 'session_expired'].includes(e.type)) };
    check('logout cancels active native SSE connections in both tabs', primaryAudit.sources.length > 0 && secondaryAudit.sources.length > 0 && [...primaryAudit.sources, ...secondaryAudit.sources].every((source) => source.closed));
    check('server expires the session cookie', !(await context.cookies(base.href)).some((cookie) => cookie.name === 'studio_session'));
    const status = await page.evaluate(async () => (await fetch('/api/v1/auth/me', { credentials: 'include', cache: 'no-store' })).status);
    check('logged-out me returns 401', status === 401);
    for (const target of [page, second]) {
      const meResponsePromise = target.waitForResponse((response) => new URL(response.url()).pathname === '/api/v1/auth/me');
      const [meResponse] = await Promise.all([meResponsePromise, target.reload({ waitUntil: 'domcontentloaded' })]);
      check('post-logout reload is rejected by the actual auth API', meResponse.status() === 401);
      await target.getByRole('button', { name: '登入 / 註冊工作室', exact: true }).waitFor();
      check('reload cannot revive the revoked browser session', await target.getByRole('button', { name: '登出工作階段', exact: true }).count() === 0 && await target.evaluate(() => window.__studioSmoke.sources.length === 0));
    }
    await screenshot('07-logged-out', page);
  });

  await step('redacted request and browser error audit', async () => {
    const unexpected = summary.requests.filter((r) => r.status >= 400 && !(r.path === '/api/v1/auth/me' && r.status === 401) && !(r.path === '/favicon.ico' && r.status === 404));
    const failed = summary.request_failures.filter((r) => !/ERR_ABORTED|NS_BINDING_ABORTED/i.test(r.error));
    check('browser never attempts an external origin', summary.blocked_requests.length === 0);
    check('no unexpected HTTP failure occurs', unexpected.length === 0, { count: unexpected.length });
    check('no unhandled browser JavaScript error occurs', summary.page_errors.length === 0);
    check('no unexpected network transport failure occurs', failed.length === 0, { count: failed.length });
    summary.unexpected_http_errors = unexpected;
  });
  summary.status = 'passed';
} catch (error) {
  summary.status = 'failed';
  summary.failure = { step: currentStep, name: error?.name ?? 'Error', message: redact(error?.message ?? error) };
  if (page && !page.isClosed()) {
    try { await screenshot('failure'); } catch { /* original error remains primary */ }
  }
  process.stderr.write(`[standalone-browser] FAILED ${currentStep}: ${redact(error?.message ?? error)}\n`);
  process.exitCode = 1;
} finally {
  try { await context?.close(); await browser?.close(); }
  catch (error) { summary.cleanup_error = redact(error?.message ?? error); summary.status = 'failed'; process.exitCode = 1; }
  summary.elapsed_ms = Math.round(performance.now() - started);
  summary.completed_at = new Date().toISOString();
  if (localPath(artifactDir)) {
    await mkdir(artifactDir, { recursive: true });
    await writeFile(join(artifactDir, 'summary.json'), JSON.stringify(summary, null, 2));
  }
  process.stdout.write(`[standalone-browser] ${summary.status.toUpperCase()} assertions=${summary.assertions.filter((a) => a.passed).length}/${summary.assertions.length} elapsed_ms=${summary.elapsed_ms}\n`);
}
