import assert from 'node:assert/strict'
import { pathToFileURL } from 'node:url'
import { apply } from '../dsh_plugin.mjs'

const [mode, sdk] = process.argv.slice(2)
const tools = [], effects = []
let asks = 0, cancelled = 0
let root
const answer = async request => {
  asks++
  assert.equal(request.agent, root)
  assert(request.signal instanceof AbortSignal)
  if (request.questions.length === 5) {
    assert.deepEqual(request.questions.map(question => question.id).sort(), ['option_1', 'option_2', 'option_3', 'option_4', 'text'])
    const labels = { option_1: 'Keep', option_2: 'Apply', option_3: 'Inspect', option_4: 'Retain' }
    return { answers: request.questions.map(question => {
      assert.equal(question.multiSelect, undefined)
      if (question.id === 'text') return { id: question.id, selected: [], custom: '  raw standard\n🙂  ' }
      assert(question.question.endsWith(labels[question.id]))
      assert.deepEqual(question.options.map(option => option.label), ['1: true', '2: false', 'Leave empty'])
      return { id: question.id, selected: [question.options[question.id === 'option_3' ? 1 : 0].label] }
    }) }
  }
  assert.equal(request.questions.length, 1, 'one wire field is one native question')
  const question = request.questions[0]
  if (question.id === 'scalar') {
    assert.equal(question.multiSelect, undefined)
    return { answers: [{ id: question.id, selected: [question.options[0].label] }] }
  }
  assert.equal(question.multiSelect, true)
  assert.equal(new Set(question.options.map(option => option.label)).size, question.options.length)
  if (mode === 'disconnect' || question.id === 'cancelled') {
    return await new Promise(resolve => {
      request.signal.addEventListener('abort', () => {
        cancelled++
        setTimeout(() => resolve({ answers: [{ id: question.id, selected: [question.options[0].label], custom: 'late answer' }] }), 10)
      }, { once: true })
    })
  }
  if (question.id === 'user-cancel') throw Object.assign(new Error('native user cancelled'), { code: 'ASK_CANCELLED' })
  if (question.id === 'unknown') return { answers: [{ id: question.id, selected: ['not an original option'] }] }
  if (question.id === 'wrong-id') return { answers: [{ id: 'another-request', selected: [question.options[0].label] }] }
  if (question.id === 'wrong-text') return { answers: [{ id: question.id, selected: [], custom: 17 }] }
  if (question.id === 'two-choices') return { answers: [{ id: question.id, selected: question.options.map(option => option.label) }] }
  if (question.id === 'over-limit') return { answers: [{ id: question.id, selected: question.options.map(option => option.label), custom: 'raw excess' }] }
  if (question.id === 'disposition') return { answers: [{ id: question.id, selected: [question.options[1].label], custom: '  原文\n😀  ' }] }
  if (question.id === 'text-only') return { answers: [{ id: question.id, selected: [], custom: 'raw alternative' }] }
  if (question.id === 'empty-text') return { answers: [{ id: question.id, selected: [question.options[0].label], custom: '' }] }
  return { answers: [{ id: question.id, selected: [question.options[0].label] }] }
}

if (sdk) {
  const load = name => import(pathToFileURL(`${sdk}/@deepseek-ai/${name}/lib/index.js`).href)
  const { Context } = await load('cordis')
  const { UserQuestionService } = await load('dsh-user-questions')
  const ctx = new Context()
  root = { id: 'original-root', ctx, session: { header: { id: 'original-root', cwd: '/original-project' } } }
  ctx.provide('agents', { get: id => id === root.id ? root : undefined, roots: () => [root] })
  new UserQuestionService(ctx)
  ctx.on('user-questions/request', answer)
} else {
  root = { id: 'original-root', session: { header: { id: 'original-root', cwd: '/original-project' } }, ctx: { get: name => name === 'userQuestions' && mode !== 'missing' ? { ask: answer } : undefined } }
}
const ctx = { logger: { warn() {} }, on() {}, effect(fn) { effects.push(fn) }, inject(_names, callback) { callback({ tools: { register(tool) { tools.push(tool); return () => {} } }, effect(fn) { effects.push(fn) } }) } }
apply(ctx)
for (let i = 0; !tools.length && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert.equal(tools.length, 1)
const invoke = tools[0].execute({ mode }, { agent: root, signal: new AbortController().signal, name: 'drive', callId: 'original-drive' })
if (mode === 'disconnect') {
  await assert.rejects(invoke, /control service closed/)
  await new Promise(resolve => setTimeout(resolve, 20))
  assert.equal(asks, 1)
  assert.equal(cancelled, 1)
} else {
  const result = await invoke
  assert.equal(result.content[0].text, 'suggestion forms complete')
  assert.equal(asks, mode === 'missing' ? 0 : 14)
  assert.equal(cancelled, mode === 'missing' ? 0 : 1)
}
for (const dispose of effects) if (typeof dispose === 'function') await dispose()
console.log(`PASS DSH suggestion form ${mode}${sdk ? ' installed service' : ''}`)
