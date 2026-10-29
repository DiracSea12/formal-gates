import assert from 'node:assert/strict'
import { apply } from '../dsh_plugin.mjs'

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
    assert.equal(asks, 3)
    return { answers: [{ id: 'value', selected: [request.questions[0].options[0].label] }] }
  },
}
root.ctx = { get(name) { if (name === 'userQuestions') return questions } }
const ctx = { logger: { warn() {} }, on() {}, effect(fn) { effects.push(fn) }, inject(_names, callback) { callback({ tools: { register(tool) { tools.push(tool); return () => {} } }, effect(fn) { effects.push(fn) } }) } }
apply(ctx)
for (let i = 0; !tools.length && i < 200; i++) await new Promise(resolve => setTimeout(resolve, 10))
assert.equal(tools.length, 1)
const controller = new AbortController()
const result = await tools[0].execute({}, { agent: root, signal: controller.signal, name: 'drive', callId: 'original-drive' })
assert.equal(result?.isError, undefined)
assert.equal(result.content[0].text, 'native forms complete')
assert.equal(asks, 3)
assert.equal(cancelled, 1)
for (const dispose of effects) if (typeof dispose === 'function') await dispose()
console.log('PASS original root native forms, typed values and per-request cancellation')
