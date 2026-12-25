import assert from 'node:assert/strict'
import { loadDshPlugin } from './dsh_plugin_fixture.mjs'

const {apply, nativeForms} = await loadDshPlugin()

const tools = []
const effects = []
const root = { id: 'original-root', session: { header: { id: 'original-root', cwd: '/original-project' } } }
let asks = 0
let cancelled = 0
const questions = {
  async ask(request) {
    asks++
    assert.equal(request.agent, root)
    assert(request.signal instanceof AbortSignal)
    if (asks === 1) {
      const byId = Object.fromEntries(request.questions.map(question => [question.id, question]))
      assert.equal(byId.choice.multiSelect, undefined)
      assert.notEqual(byId.choice.options[0].label, byId.choice.options[1].label)
      return { answers: [
        { id: 'choice', selected: [byId.choice.options[1].label] },
        { id: 'text', selected: [], custom: '  original text\n😀  ' },
        { id: 'count', selected: [], custom: '17' },
      ] }
    }
    if (asks === 2) {
      return await new Promise(resolve => {
        request.signal.addEventListener('abort', () => {
          cancelled++
          setTimeout(() => resolve({ answers: [{ id: 'value', selected: ['true'] }] }), 5)
        }, { once: true })
      })
    }
    if (asks === 4) {
      const question = request.questions[0]
      assert.equal(question.id, 'reason')
      assert.deepEqual(question.options.map(option => option.label), ['Leave empty'])
      return { answers: [{ id: 'reason', selected: [], custom: 'ordinary note' }] }
    }
    if (asks >= 5) {
      const question = request.questions[0]
      assert.equal(request.questions.length, 1)
      assert.equal(question.id, 'reason')
      assert.equal(question.intent, undefined)
      assert.equal(question.multiSelect, true)
      assert.equal(question.question, 'Original native form')
      assert.equal(question.detail, '请只勾选一项。\n\n说明（选填）\n\n原来只检查命令的语法。改为检查命令、原测试和新增测试的语法。')
      assert.deepEqual(question.options.map(option => option.label), ['接受', '拒绝'])
      if (asks === 7) throw Object.assign(new Error('user cancelled'), { code: 'ASK_CANCELLED' })
      return { answers: [{ id: 'reason', selected: [question.options[asks - 5].label], custom: '  original note\n🙂  ' }] }
    }
    assert.equal(asks, 3)
    return { answers: [{ id: 'value', selected: [request.questions[0].options[0].label] }] }
  },
}
root.ctx = { get(name) { if (name === 'userQuestions') return questions } }
root.ctx.effect ??= fn => effects.push(fn)
const ctx = { logger: { warn() {} }, on() {}, effect(fn) { effects.push(fn) }, inject(_names, callback) { callback({ ...ctx, tools: { register(tool) { tools.push(tool); return () => {} } }, effect(fn) { effects.push(fn) } }) } }
apply(ctx)
for (let i = 0; !tools.length && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert.equal(tools.length, 1)
const controller = new AbortController()
const result = await tools[0].execute({}, { agent: root, signal: controller.signal, name: 'drive', callId: 'original-drive' })
assert.equal(result?.isError, undefined)
assert.equal(result.content[0].text, 'native forms complete')
assert.equal(asks, 7)
assert.equal(cancelled, 1)
for (const effect of [...effects].reverse()) { const cleanup = effect(); if (typeof cleanup === 'function') await cleanup() }

const confirmation = {
  mode: 'form', message: '确认本次选择',
  requestedSchema: {type: 'object', 'x-formal-gates-confirmation': true, properties: {reason: {type: 'string'}}},
}
for (const answer of [
  {id: 'reason', selected: []},
  {id: 'reason', selected: [], custom: '接受'},
  {id: 'reason', selected: ['接受', '拒绝'], custom: '保留原决定'},
  {id: 'reason', selected: ['未提供的选项']},
  {id: 'other', selected: ['拒绝']},
]) {
  const service = {
    async ask(request) {
      assert.equal(request.agent, agent)
      assert.equal(request.signal, controller.signal)
      assert.deepEqual(request.questions.map(item => item.id), ['reason'])
      return {answers: [answer]}
    },
  }
  const agent = {ctx: {get: name => name === 'userQuestions' ? service : undefined}}
  await assert.rejects(nativeForms({agent})(confirmation, controller.signal), /accept or decline action/)
}
console.log('PASS original root native forms, typed values and per-request cancellation')
