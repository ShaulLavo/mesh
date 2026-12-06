import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdir, readFile } from 'node:fs/promises';
import { resolve } from 'node:path';

function fixturePage({ mount = true } = {}) {
  const initializer = mount ? `
    document.addEventListener('DOMContentLoaded', () => {
      window.actionCalls = 0;
      window.disposePill = FloatingPill.mountFloatingPill({
        stylesheetHref: '/pill.css',
        actions: [
          { id: 'run', kind: 'button', label: 'Run action', content: '●', onSelect: () => window.actionCalls++ },
          { id: 'details', kind: 'link', label: 'Open details', content: '↗', href: '/details' },
        ],
      });
    }, { once: true });` : '';
  return `<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"><script defer nonce="test" src="/pill.js"></script><script nonce="test">${initializer}</script></head><body><h1>Floating pill fixture</h1><p>Actions belong to the caller.</p></body></html>`;
}

export async function startFixtureServer({ assets = new URL('../../../internal/apppill/assets/', import.meta.url), allowUnmounted = false } = {}) {
  const artifacts = process.env.MESH_PILL_ARTIFACTS_DIR;
  if (artifacts) await mkdir(resolve(artifacts), { recursive: true });
  const script = await readFile(new URL('pill.js', assets));
  const stylesheet = await readFile(new URL('pill.css', assets));
  const server = createServer((request, response) => {
    response.setHeader('Cache-Control', 'no-store');
    if (request.url === '/pill.js') {
      response.setHeader('Content-Type', 'application/javascript; charset=utf-8');
      response.end(script);
      return;
    }
    if (request.url === '/pill.css') {
      response.setHeader('Content-Type', 'text/css; charset=utf-8');
      response.end(stylesheet);
      return;
    }
    const address = server.address();
    assert(address && typeof address === 'object');
    const requestOrigin = `http://127.0.0.1:${address.port}`;
    response.setHeader('Content-Type', 'text/html; charset=utf-8');
    response.setHeader('Content-Security-Policy', `default-src 'none'; script-src 'nonce-test'; style-src ${requestOrigin}/pill.css`);
    response.end(fixturePage({ mount: !allowUnmounted || request.url !== '/unmounted' }));
  });
  await new Promise((resolveListen, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolveListen);
  });
  const address = server.address();
  assert(address && typeof address === 'object');
  const origin = `http://127.0.0.1:${address.port}`;
  const close = () => new Promise((resolveClose, reject) => server.close(error => error ? reject(error) : resolveClose()));
  return { origin, artifacts, close };
}

export async function withFixturePage(browser, contextOptions, work) {
  const context = await browser.newContext(contextOptions);
  try {
    const page = await context.newPage();
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    return await work(page, errors);
  } finally {
    await context.close();
  }
}
