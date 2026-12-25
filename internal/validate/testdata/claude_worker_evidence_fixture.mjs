// Capture the native worker record wire and publish its original evidence in fixture storage.
import assert from 'node:assert/strict'

export function recordEvidence(files, args, operation) {
  assert.equal(args.operation, 'record')
  assert.deepEqual(args.execution, operation.execution)
  assert.equal(args.root, operation.request.engine.root)
  assert.equal(args.runId, operation.execution.runId)
  assert.deepEqual(args.source, {session: operation.parent, permissionMode: 'bypassPermissions'})
  assert.equal(args.arguments.requestDigest, operation.requestDigest)
  const record = args.arguments
  if (record.read !== undefined) {
    assert.deepEqual(Object.keys(record).sort(), ['read', 'requestDigest'])
    assert(['events', 'start-failed'].includes(record.read))
    const source = operation.directory + (record.read === 'events' ? '/native-events.jsonl' : '/native-observation-start.json')
    const text = files.get(source)
    return text === undefined ? {source} : {source, text, ...(record.read === 'events' ? {offset: Buffer.byteLength(text)} : {})}
  }
  assert.equal([record.event, record.events, record.observation].filter(value => value !== undefined).length, 1, 'record one original evidence kind')
  let source, body
  if (record.event) {
    assert.deepEqual(Object.keys(record).sort(), ['event', 'offset', 'requestDigest'])
    source = operation.directory + '/native-events.jsonl'
    const previous = Buffer.from(files.get(source) ?? '')
    const row = Buffer.from(JSON.stringify(record.event) + '\n')
    assert(record.offset >= 0 && record.offset <= previous.length)
    const offset = record.offset + row.length
    if (record.offset === previous.length) files.set(source, Buffer.concat([previous, row]).toString())
    else assert.deepEqual(previous.subarray(record.offset, offset), row)
    return {source, offset}
  } else if (record.events) {
    assert.deepEqual(Object.keys(record).sort(), ['events', 'requestDigest'])
    source = operation.directory + '/native-events.jsonl'
    body = record.events.map(value => JSON.stringify(value)).join('\n') + '\n'
  } else {
    assert.deepEqual(Object.keys(record).sort(), ['observation', 'requestDigest'])
    const original = record.observation
    assert.deepEqual(original.execution, operation.execution)
    assert.equal(original.requestDigest, operation.requestDigest)
    assert.equal(original.native.session, operation.parent)
    assert(original.eventId.startsWith(operation.execution.executionId + ':sha256:'))
    let suffix = original.kind === 'start-failed' ? 'start' : original.eventId.split(':sha256:')[1]
    if (original.kind === 'stop-accepted' && original.stopDelivery) {
      assert.equal(original.controlRequestId, operation.controlRequestId)
      assert.equal(original.stopDelivery, operation.stopDelivery)
      suffix = 'stop-' + original.stopDelivery
    }
    source = operation.directory + '/native-observation-' + suffix + '.json'
    assert.equal(original.source, source)
    body = JSON.stringify(original) + '\n'
  }
  files.set(source, body)
  return {source}
}
