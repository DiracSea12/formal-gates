import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { createDshSession, loadDshPlugin, mountDshSDKTools, mountDshSessions } from './dsh_plugin_fixture.mjs'

const {apply} = await loadDshPlugin()

const [base] = process.argv.slice(2)
const load = name => import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
const { Context } = await load('cordis')
const { SystemPrompt } = await load('dsh-system-prompt')
const { SessionQueryEngine } = await load('dsh-session-query')
const { createToolResultMessage } = await load('dsh-llm')

const ctx = new Context()
new SystemPrompt(ctx, SystemPrompt.Config({}))
await mountDshSessions(ctx, load)
const session = await createDshSession(ctx, 'original-reply-session', {cwd:'/original-project'})
session.append('turn/start', { turn: 0 })
new SessionQueryEngine(ctx)
const {tools} = await mountDshSDKTools(ctx, load)
const agent = { ctx, session }
const plugin = ctx.plugin({apply: scope => apply(scope, {provider: 'deepseek-harness'})})
for (let i = 0; !tools.get('drive', agent) && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert(tools.get('drive', agent))

async function invoke(mode, callId, record) {
  let call
  if (record) call = session.append('tool/call', { turn: 0, step: 0, callId, name: 'drive', arguments: JSON.stringify({ mode }) })
  const batch = await tools.execute({ calls: [{ type: 'tool-call', id: callId, name: 'drive', arguments: JSON.stringify({ mode }) }], agent, signal: new AbortController().signal })
  assert.equal(batch.results.length, 1)
  assert.equal(batch.results[0].callId, callId)
  const result = batch.results[0].result
  if (record) {
    const message = createToolResultMessage({ callId, content: result.content, isError: result.isError })
    session.append('tool/result', { turn: 0, step: 0, message, ...(result.meta ? { meta: result.meta } : {}) }, { surfaceOp: 'append', sourceEventSeqs: [call.seq] })
  }
  return result
}

const original = await invoke('original', 'first-call', true)
assert.equal(original.isError, false)
const visible = tools.get('drive', agent).presentResult({ mode: 'original' }, original)
assert.deepEqual(visible.content, original.value.content)
assert.deepEqual(original.content, [{type: 'text', text: '原待办保留。\n  原话\n保留空白  '}])
console.log('PASS DSH SDK original tool result and friendly UI')

const child = await invoke('child', 'child-call', true)
assert.equal(child.isError, false)
assert.deepEqual(child.content, [{type: 'text', text: '子流程 1\n\n原待办保留。\n  原话\n保留空白  '}])
assert.deepEqual(tools.get('drive', agent).presentResult({mode: 'child'}, child).content, child.value.content)
console.log('PASS DSH SDK child replies keep their readable text')
await plugin.dispose()
