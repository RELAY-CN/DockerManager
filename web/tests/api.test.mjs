import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/api.ts', import.meta.url), 'utf8');
const compiled = ts.transpileModule(source, { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } });
const { mutate } = await import(`data:text/javascript;base64,${Buffer.from(compiled.outputText).toString('base64')}`);

test('响应丢失后经过登录失效仍使用原幂等键', async () => {
  const pending = new Map();
  globalThis.sessionStorage = {
    getItem: key => pending.get(key),
    setItem: (key, value) => pending.set(key, value),
    removeItem: key => pending.delete(key)
  };
  const keys = [];
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async (_url, options) => {
    keys.push(options.headers['Idempotency-Key']);
    if (keys.length === 1) throw new TypeError('response lost');
    return new Response(JSON.stringify(keys.length === 2 ? { error: 'authentication required' } : { id: 'workload' }), { status: keys.length === 2 ? 401 : 202 });
  };
  try {
    await assert.rejects(mutate('/workloads', { name: 'demo' }));
    await assert.rejects(mutate('/workloads', { name: 'demo' }));
    assert.deepEqual({ id: 'workload' }, await mutate('/workloads', { name: 'demo' }));
    assert.equal(keys[0], keys[1]);
    assert.equal(keys[0], keys[2]);
    assert.equal(0, pending.size);
  } finally {
    globalThis.fetch = originalFetch;
  }
});
