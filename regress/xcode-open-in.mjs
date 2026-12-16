// Run by hand on macOS: menu contents depend on the installed applications.
import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { createInterface } from 'node:readline/promises';

const require = createRequire(new URL('../frontend/package.json', import.meta.url));
const { chromium, expect } = require('@playwright/test');
const [binary, ...args] = process.argv.slice(2);
const option = (name, fallback) => {
  const index = args.indexOf(name);
  return index < 0 ? fallback : args[index + 1];
};
const expected = option('--expect');
const screenshots = option('--screenshots');
const scheme = option('--scheme', 'dark');
const viewport = option('--viewport', 'desktop');
if (!binary || !['absent', 'present'].includes(expected) || !screenshots || !['dark', 'light'].includes(scheme) || !['desktop', 'phone'].includes(viewport)) {
  throw new Error('Usage: node regress/xcode-open-in.mjs BINARY --expect absent|present --screenshots DIR [--scheme dark|light] [--viewport desktop|phone] [--click]');
}
const dir = await mkdtemp(path.join(os.tmpdir(), 'agentsview-xcode-'));
let server;
let browser;
try {
  const project = path.join(dir, 'project');
  await mkdir(project);
  const workspace = path.join(project, 'Example.xcworkspace');
  const xcodeProject = path.join(project, 'Example.xcodeproj');
  await mkdir(workspace);
  await mkdir(xcodeProject);
  await writeFile(path.join(workspace, 'contents.xcworkspacedata'), '<?xml version="1.0" encoding="UTF-8"?>\n<Workspace version="1.0"><FileRef location="group:Example.xcodeproj"/></Workspace>\n');
  await writeFile(path.join(xcodeProject, 'project.pbxproj'), `// !$*UTF8*$!
{
  archiveVersion = 1;
  classes = {};
  objectVersion = 56;
  objects = {
    A00000000000000000000001 = { isa = PBXProject; buildConfigurationList = A00000000000000000000003; compatibilityVersion = "Xcode 14.0"; mainGroup = A00000000000000000000002; targets = (); };
    A00000000000000000000002 = { isa = PBXGroup; children = (); sourceTree = "<group>"; };
    A00000000000000000000003 = { isa = XCConfigurationList; buildConfigurations = (A00000000000000000000004); defaultConfigurationName = Debug; };
    A00000000000000000000004 = { isa = XCBuildConfiguration; buildSettings = {}; name = Debug; };
  };
  rootObject = A00000000000000000000001;
}
`);
  const sessionID = '12345678-1234-4123-8123-123456789abc';
  const sessions = path.join(dir, '.claude', 'projects', project.replace(/[^a-zA-Z0-9]/g, '-'));
  await mkdir(sessions, { recursive: true });
  const timestamp = new Date().toISOString();
  const messages = ['Open this project', 'Show the workspace'].map((content, i) => ({
    type: 'user', uuid: `user-${i + 1}`, sessionId: sessionID, cwd: project,
    timestamp, message: { role: 'user', content },
  }));
  await writeFile(path.join(sessions, `${sessionID}.jsonl`), messages.map(message => JSON.stringify(message)).join('\n') + '\n');
  const port = await new Promise((resolve, reject) => {
    const listener = net.createServer();
    listener.once('error', reject);
    listener.listen(0, '127.0.0.1', () => {
      const port = listener.address().port;
      listener.close(() => resolve(port));
    });
  });
  const base = `http://127.0.0.1:${port}`;
  server = spawn(path.resolve(binary), ['serve', '--host=127.0.0.1', `--port=${port}`, '--no-browser', '--no-update-check', '--require-auth=false'], {
    env: { ...process.env, HOME: dir, XDG_CONFIG_HOME: path.join(dir, 'config'), XDG_CACHE_HOME: path.join(dir, 'cache'), XDG_STATE_HOME: path.join(dir, 'state'), AGENTSVIEW_DATA_DIR: path.join(dir, 'data'), AGENTSVIEW_TELEMETRY_ENABLED: '0' },
    stdio: 'inherit',
  });
  browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ colorScheme: scheme, deviceScaleFactor: 2, viewport: viewport === 'phone' ? { width: 390, height: 844 } : { width: 1280, height: 900 }, isMobile: viewport === 'phone', hasTouch: viewport === 'phone' });
  await expect.poll(async () => {
    try {
      const response = await page.request.get(`${base}/api/v1/sessions`);
      return response.ok() && JSON.stringify(await response.json()).includes(sessionID);
    } catch { return false; }
  }, { timeout: 30000 }).toBe(true);
  await page.goto(`${base}/sessions/${sessionID}`);
  await page.locator('.resume-btn').click();
  const menu = page.locator('.open-menu');
  await expect(menu.getByRole('button', { name: 'Finder', exact: true })).toBeVisible();
  const xcode = menu.getByRole('button', { name: 'Xcode', exact: true });
  const found = await xcode.count();
  await mkdir(screenshots, { recursive: true });
  await menu.screenshot({ path: path.join(screenshots, `xcode-${scheme}-${viewport}.png`) });
  if (found && (expected === 'present' || args.includes('--click'))) {
    await xcode.click();
    if (expected === 'present') {
      await expect(page.locator('.resume-btn.has-feedback-success')).toBeVisible();
      if (!process.stdin.isTTY) throw new Error('A terminal is required to confirm the workspace opened in Xcode');
      const input = createInterface({ input: process.stdin, output: process.stdout });
      let answer;
      try { answer = await input.question(`Did ${workspace} open in Xcode with Example.xcodeproj in the navigator? Type yes to confirm: `); } finally { input.close(); }
      if (answer.trim().toLowerCase() !== 'yes') throw new Error('Workspace opening was not confirmed');
    }
  }
  expect(found).toBe(expected === 'present' ? 1 : 0);
} finally {
  await browser?.close();
  if (server && server.exitCode === null && server.signalCode === null) {
    const exited = new Promise(resolve => server.once('exit', resolve));
    server.kill('SIGTERM');
    const timer = setTimeout(() => server.kill('SIGKILL'), 10000);
    try { await exited; } finally { clearTimeout(timer); }
  }
  await rm(dir, { recursive: true, force: true });
}
