// Run the installed chat node against the fixture's session and visible-frame callbacks.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'
import {runInNewContext} from 'node:vm'

export async function displayDshRecord(record, acknowledge) {
  let definition, slot, component, effect, intersect, receipt
  const frames = []
  const document = {visibilityState: 'hidden', addEventListener() {}, removeEventListener() {}}
  const react = {
    useEffect(callback) { effect = callback },
    useRef() { return {current: null} },
    useState() { return ['', assert.fail] },
    createElement(type, props, text) {
      if (props?.ref) props.ref.current = {textContent: text}
      return {type, text}
    },
  }
  const ctx = {
    uiConversation: {events: {register(value) { definition = value }}},
    slots: {
      inject(name, mount) { assert.equal(name, 'conversation.chat.node'); mount() },
      register(spec, render) { slot = spec; component = render },
    },
    connection: {rpc: {call(path, method, payload) {
      assert.equal(path, '/api')
      assert.equal(method, 'formal-gates/confirmation-display')
      assert.equal(payload.session, record.session)
      assert.equal(payload.receipt, record.receipt)
      assert.equal(receipt, undefined)
      receipt = acknowledge(payload.session, payload.receipt)
      return receipt.then(response => response.result)
    }}},
  }
  runInNewContext(readFileSync(new URL('../dsh_client.js', import.meta.url), 'utf8'), {
    window: {__ModuleLoader__: {load(module) { module.factory(() => react).apply(ctx) }}},
    document, requestAnimationFrame(callback) { frames.push(callback) },
    IntersectionObserver: class {
      constructor(callback) { intersect = visible => callback([{isIntersecting: visible}]) }
      observe(text) { assert.equal(text.textContent, record.body) }
      disconnect() {}
    },
  })
  const event = {type: 'plugin:formal-gates/confirmation', data: record, seq: 3, ignorable: true}
  const match = definition.match(event)
  assert.equal(match.id, record.receipt)
  assert.equal(definition.match({type: 'tool/result', data: {meta: {'formal-gates/confirmation': record}}}), null)
  const start = {event, location: {kind: 'session'}}
  const node = definition.buildViewNode({...match, start, state: definition.start({}, start)})
  assert.equal(node.kind, slot.key)
  assert.equal(node.visibility, 'visible')
  assert.equal(component({node, ...slot.inject('another-session')}), null)
  component({node, ...slot.inject(record.session)})
  const unmount = effect()
  intersect(true)
  assert.equal(frames.length, 0)
  document.visibilityState = 'visible'
  intersect(false)
  assert.equal(frames.length, 0)
  intersect(true)
  frames.shift()()
  assert.equal(receipt, undefined)
  frames.shift()()
  assert(receipt)
  unmount()
  return receipt
}
