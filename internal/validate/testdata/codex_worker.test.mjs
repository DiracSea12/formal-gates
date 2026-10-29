import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'

const source = readFileSync(new URL('../codex_worker.js', import.meta.url), 'utf8')
const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor
const run = new AsyncFunction('tools', 'ALL_TOOLS', 'input', 'text', 'yieldControl', source)
const nativeNames = ['spawn_agent', 'followup_task', 'list_agents', 'interrupt_agent']
const catalog = nativeNames.map(name => ({name: 'configured_native__' + name, description: 'actual native tool'}))
catalog.push({name: 'mcp__formal_gates__drive', description: 'consumer in the actual source service'})
catalog.push({name: 'mcp__other_service__drive', description: 'another workflow consumer'})
const worker = (name, session = '') => ({provider: 'codex', material: {path: name}, native: {operation: 'start', taskName: name, reference: {session}, target: '/root/' + name, prompt: 'original:' + name, model: 'selected-model', reasoningEffort: 'high'}})
const views = [
  {boundary: 'ASK', run: {questions: ['original-user-decision']}, hostWorkers: [worker('first')], children: [{boundary: 'ASK', hostWorkers: [worker('second')]}]},
  {hostWorkers: [worker('first', 'actual-first')], hostActions: [{actionId: 'signed-second', payloadDigest: 'sha256:second', native: {reference: {session: 'actual-second', parent: 'actual-parent', turn: 'second-turn'}, target: '/root/second'}}]},
  {hostWorkers: [worker('first', 'actual-first')]},
  {boundary: 'ASK', run: {questions: ['original-user-decision']}},
]
const calls = []
const tools = Object.fromEntries(nativeNames.map(name => ['configured_native__' + name, async input => {calls.push({name, input})}]))
tools.mcp__formal_gates__drive = async input => {
  calls.push({name: 'drive', input})
  return {content: [{type: 'text', text: JSON.stringify(views.shift())}]}
}
const result = await run(tools, catalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original-root', run: 3})
assert.equal(JSON.parse(result.content[0].text).boundary, 'ASK')
assert.deepEqual(calls.filter(call => call.name === 'spawn_agent').map(call => call.input), ['first', 'second'].map(name => ({task_name: name, message: 'original:' + name, fork_turns: 'none', model: 'selected-model', reasoning_effort: 'high'})))
assert.deepEqual(calls.find(call => call.name === 'followup_task').input, {target: '/root/first', message: 'original:first'})
assert.deepEqual(calls.find(call => call.name === 'interrupt_agent').input, {target: '/root/second'})
assert.equal(calls.filter(call => call.name === 'list_agents').length, 3)
const driveInputs = calls.filter(call => call.name === 'drive').map(call => call.input)
assert.deepEqual(driveInputs, [
  {root: 'original-root', run: 3, source: {transport: 'codex-code-mode'}},
  {root: 'original-root', run: 3, source: {transport: 'codex-code-mode'}},
  {root: 'original-root', run: 3, source: {transport: 'codex-code-mode', observeInterruptions: [{actionId: 'signed-second', payloadDigest: 'sha256:second', reference: {session: 'actual-second', parent: 'actual-parent', turn: 'second-turn'}}]}},
  {root: 'original-root', run: 3, source: {transport: 'codex-code-mode'}},
])

const consumerCatalog = [{name: 'mcp__formal_gates__drive'}]
for (const boundary of [
  {boundary: 'COMPLETE', hostActions: [], hostWorkers: []},
  {boundary: 'ASK', run: {questions: ['original-user-decision']}},
  {boundary: 'WAIT', hostWorkers: [{...worker('other-host'), provider: 'claude'}], hostActions: [{native: {reference: {provider: 'claude'}}}]},
]) {
  let drives = 0
  const consumer = {mcp__formal_gates__drive: async input => {
    drives++
    assert.deepEqual(input, {root: 'original-root', run: 3, source: {transport: 'codex-code-mode'}})
    return {structuredContent: boundary}
  }}
  assert.strictEqual((await run(consumer, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original-root', run: 3})).structuredContent, boundary)
  assert.equal(drives, 1, 'the original consumer owns boundaries that require no native child operation')
}
for (const boundary of [
  {hostWorkers: [worker('new-child')]},
  {children: [{hostWorkers: [worker('continuing-child', 'original-child')]}]},
  {hostWorkers: [{...worker('observed-child', 'original-child'), native: {operation: 'observe'}}]},
  {children: [{hostActions: [{native: {reference: {provider: 'codex'}, target: '/root/original-child'}}]}]},
]) {
  let drives = 0
  await assert.rejects(run({mcp__formal_gates__drive: async () => {
    drives++
    return {structuredContent: boundary}
  }}, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source'}), /HOST_SUBAGENT_UNAVAILABLE/)
  assert.equal(drives, 1, 'missing native capability must fail at the original projected child responsibility')
}
let touched = false
await assert.rejects(run({mcp__formal_gates__drive: async () => {touched = true}}, consumerCatalog, {}), /Original program source tool identity is required/)
assert.equal(touched, false, 'invalid source identity must not touch the original run')
let otherEffect = false
let reports = 0
const failures = {...tools,
  configured_native__spawn_agent: async input => {
    if (input.task_name === 'failed') throw new Error('actual native creation failure')
    await Promise.resolve()
    otherEffect = true
  },
  mcp__formal_gates__drive: async input => {
    if (!input.dispatchErrors) return {structuredContent: {hostWorkers: [worker('failed'), worker('other-effect')]}}
    reports++
    assert.equal(otherEffect, true, 'all native outcomes must settle before reporting failures')
    assert.deepEqual(input.dispatchErrors, [{material: {path: 'failed'}, resumeActionId: '', afterTurn: '', operation: 'spawn_agent', input: {task_name: 'failed', message: 'original:failed', fork_turns: 'none', model: 'selected-model', reasoning_effort: 'high'}, error: 'actual native creation failure'}])
    return {structuredContent: {boundary: 'BLOCKED', blocked: {failed: 'HOST_DISPATCH_OUTCOME_UNKNOWN: actual native creation failure'}}}
  },
}
assert.equal((await run(failures, catalog, {sourceTool: 'mcp__formal_gates__program_source'})).structuredContent.boundary, 'BLOCKED')
assert.equal(reports, 1)
let continuationReport
const continuationFailure = worker('continuing', 'original-child')
continuationFailure.native.reference.afterTurn = 'original-turn'
continuationFailure.resumeActionId = 'original-resume'
await run({...tools, configured_native__followup_task: async () => ({isError: true, content: [{type: 'text', text: 'actual followup rejection'}]}), mcp__formal_gates__drive: async input => {
  if (!input.dispatchErrors) return {structuredContent: {hostWorkers: [continuationFailure]}}
  continuationReport = input.dispatchErrors[0]
  return {structuredContent: {boundary: 'BLOCKED'}}
}}, catalog, {sourceTool: 'mcp__formal_gates__program_source'})
assert.deepEqual(continuationReport, {material: {path: 'continuing'}, resumeActionId: 'original-resume', afterTurn: 'original-turn', operation: 'followup_task', input: {target: '/root/continuing', message: 'original:continuing'}, error: 'actual followup rejection'})
const ambiguous = {...tools, ...Object.fromEntries(nativeNames.map(name => ['another__' + name, async () => {}]))}
for (const unavailable of [
  {tools: ambiguous, catalog: [...catalog, ...nativeNames.map(name => ({name: 'another__' + name}))]},
  {tools: {...tools, configured_native__list_agents: undefined}, catalog},
  {tools, catalog: catalog.filter(entry => entry.name !== 'configured_native__interrupt_agent')},
]) {
  let drives = 0
  await assert.rejects(run({...unavailable.tools, mcp__formal_gates__drive: async () => {
    drives++
    return {structuredContent: {hostWorkers: [worker('required-child')]}}
  }}, unavailable.catalog, {sourceTool: 'mcp__formal_gates__program_source'}), /HOST_SUBAGENT_UNAVAILABLE/)
  assert.equal(drives, 1)
}
console.log('PASS: original consumer boundaries without native tools; complete and unique native capability required only for child responsibilities')
console.log('PASS: original projections, parallel spawn, continuation, interruption, unavailable host and native failure')

const confirmationCatalog = [...catalog, ...['confirm_control', 'confirm_native'].map(name => ({name: 'mcp__formal_gates__' + name}))]
const materialFeedback = {boundary: 'HOST_FEEDBACK', feedback: JSON.stringify({root: 'original', run: {runId: 'original-review', revision: 12}, materials: [{content: 'Complete original revised requirement'}], reviewDelta: [{hunks: ['Original complete changes']}], requirementPackage: {source: 'REVIEW_FINDING_P2', findingDigest: 'sha256:original'}})}
const materialArguments = {root: 'original', run: 2, candidate: 7}
for (const projected of [false, true]) {
  const order = []
  const originalCalls = []
  const materialBridge = {...tools,
    mcp__formal_gates__drive: async () => {
      order.push('drive')
      return {structuredContent: order.filter(item => item === 'drive').length === 1 ? {hostConfirmations: [{tool: 'confirm_control', arguments: materialArguments}]} : {boundary: 'ASK'}}
    },
    mcp__formal_gates__confirm_control: async input => {
      originalCalls.push(input)
      order.push('confirm')
      assert.deepEqual(input, materialArguments)
      return {structuredContent: originalCalls.length === 1 ? materialFeedback : {status: 'ACCEPTED'}}
    },
  }
  const result = await run(materialBridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original', run: 2, ...(projected ? {} : {candidate: 7})}, text => order.push(text), async () => order.push('yield'))
  assert.strictEqual(result.structuredContent, materialFeedback)
  assert.deepEqual(order, [...(projected ? ['drive'] : []), 'confirm'])
  assert.equal(originalCalls.length, 1, 'feedback must return before another original confirmation call')
  if (projected) assert.strictEqual(originalCalls[0], materialArguments)
}
for (const outcome of [materialFeedback, {boundary: 'HOST_FEEDBACK', feedback: 'Complete updated original review after acceptance'}]) {
  const order = []
  let confirmations = 0
  const materialBridge = {...tools, mcp__formal_gates__confirm_control: async () => {confirmations++; return {structuredContent: outcome}}}
  const pending = await run(materialBridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', ...materialArguments}, text => order.push(text), async () => order.push('yield'))
  assert.strictEqual(pending.structuredContent, outcome)
  assert.deepEqual(order, [])
  assert.equal(confirmations, 1, 'tool output must not retry the business confirmation')
  confirmations = 0
  assert.strictEqual((await run(materialBridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', ...materialArguments})).structuredContent, outcome)
  assert.equal(confirmations, 1)
  confirmations = 0
  assert.strictEqual((await run(materialBridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', ...materialArguments}, () => {throw new Error('hidden output forbidden')}, async () => {throw new Error('yield forbidden')})).structuredContent, outcome)
  assert.equal(confirmations, 1)
}
let originalDecisionCalls = 0
await assert.rejects(run({...tools, mcp__formal_gates__confirm_control: async () => {originalDecisionCalls++; return {isError: true, content: [{type: 'text', text: 'Actual native decision was cancelled'}]}}}, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', ...materialArguments}, () => {}, async () => {}), /Actual native decision was cancelled/)
assert.equal(originalDecisionCalls, 1)
console.log('PASS: original material boundary returned before another direct/projected confirmation, without hidden output or yield')
for (const tool of ['confirm_control', 'confirm_native']) {
  const arguments_ = tool === 'confirm_control' ? {root: 'original', run: 2, candidate: 7, summary: 'Exact reviewed plan'} : {root: 'original', run: 2, material: 'original/native-answer', summary: 'Exact native permission'}
  const pending = {tool, arguments: arguments_}
  let drives = 0, confirmations = 0
  const bridge = {...tools, mcp__formal_gates__drive: async input => {
    drives++
    assert.deepEqual(input, {root: 'original', run: 2, source: {transport: 'codex-code-mode'}})
    return {structuredContent: drives === 1 ? {children: [{hostConfirmations: [pending]}]} : {boundary: 'ASK'}}
  }, ['mcp__formal_gates__' + tool]: async arguments_ => {
    confirmations++
    assert.strictEqual(arguments_, pending.arguments, 'the driver must forward the exact original arguments object')
    assert.equal(arguments_.source, undefined, 'confirmation must not reuse drive source transport')
    return {structuredContent: {status: 'ACCEPTED'}}
  }}
  assert.equal((await run(bridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original', run: 2})).structuredContent.boundary, 'ASK')
  assert.equal(confirmations, 1)
  assert.equal(drives, 2)
  for (const error of [new Error('host rejected'), new Error('host cancelled'), {isError: true, content: [{type: 'text', text: 'native failure'}]}]) {
    drives = 0
    const refused = {...bridge, ['mcp__formal_gates__' + tool]: async () => {if (error instanceof Error) throw error; return error}}
    await assert.rejects(run(refused, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original', run: 2}), /host rejected|host cancelled|native failure/)
    assert.equal(drives, 1, 'refused confirmation must not consume or retry')
  }
  drives = 0
  await assert.rejects(run(bridge, catalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original', run: 2}), /HOST_PERMISSION_UNAVAILABLE/)
  assert.equal(drives, 1)
  confirmations = 0
  const unrecorded = {...bridge, mcp__formal_gates__drive: async () => ({structuredContent: {hostConfirmations: [pending]}})}
  assert.equal((await run(unrecorded, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source'})).structuredContent.hostConfirmations[0], pending)
  assert.equal(confirmations, 1, 'unrecorded tool success must retain the original pending operation without repeated prompts')
}
await assert.rejects(run({...tools, mcp__formal_gates__drive: async () => ({structuredContent: {hostConfirmations: [{tool: 'submit', arguments: {approved: true}}]}})}, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source'}), /unsupported/)
console.log('PASS: exact same-service confirmation calls, original pending receipts, refusal, cancellation and unavailable channel')

const fullProduct = '# Product review\nOriginal PASS\nComplete finding and evidence\nEnd of report'
const fullReadiness = '# Technical review\nOriginal PASS\nNo findings\nEnd of report'
const feedbackViews = [
  {boundary: 'REVIEW_FEEDBACK', run: {runId: 'root', reviewFeedback: fullProduct}},
  {boundary: 'HOST_FEEDBACK', run: {runId: 'root', reviewFeedback: fullProduct}, children: [{boundary: 'REVIEW_FEEDBACK', run: {runId: 'child', reviewFeedback: fullReadiness}}]},
  {boundary: 'WAIT', run: {runId: 'root'}},
]
const feedbackOrder = []
const feedbackTools = {...tools, mcp__formal_gates__drive: async () => {feedbackOrder.push('drive'); return {structuredContent: feedbackViews.shift()}}}
for (const boundary of ['REVIEW_FEEDBACK', 'HOST_FEEDBACK', 'WAIT']) {
  assert.equal((await run(feedbackTools, catalog, {sourceTool: 'mcp__formal_gates__program_source'}, () => {throw new Error('hidden output forbidden')}, async () => {throw new Error('yield forbidden')})).structuredContent.boundary, boundary)
}
assert.deepEqual(feedbackOrder, ['drive', 'drive', 'drive'])
const disposedFeedback = fullProduct + '\n用户处置：\n已搁置，未声称修复\n用户处置理由：\nContinue from the same original Ask'
const nextOriginalAsk = {boundary: 'ASK', run: {runId: 'review-run', questions: [{control: 'CONFIRM_TOPOLOGY'}]}}
const dispositionViews = [
  {boundary: 'REVIEW_FEEDBACK', run: {runId: 'review-run', reviewFeedback: fullProduct}},
  {boundary: 'REVIEW_FEEDBACK', run: {runId: 'review-run', reviewFeedback: disposedFeedback}},
  nextOriginalAsk,
]
const dispositionOrder = []
const dispositionTools = {...tools, mcp__formal_gates__drive: async input => {
  assert.deepEqual(input, {root: 'original-root', run: 1, source: {transport: 'codex-code-mode'}})
  dispositionOrder.push('drive')
  return {structuredContent: dispositionViews.shift()}
}}
for (const boundary of ['REVIEW_FEEDBACK', 'REVIEW_FEEDBACK', 'ASK']) {
  assert.equal((await run(dispositionTools, catalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original-root', run: 1})).structuredContent.boundary, boundary)
}
assert.deepEqual(dispositionOrder, ['drive', 'drive', 'drive'])
let feedbackDrives = 0
const sameFeedback = {boundary: 'REVIEW_FEEDBACK', run: {runId: 'root', reviewFeedback: fullProduct}}
const unavailableFeedback = {...tools, mcp__formal_gates__drive: async () => {feedbackDrives++; return {structuredContent: sameFeedback}}}
for (const helpers of [[], [() => {throw new Error('hidden output forbidden')}, async () => {throw new Error('yield forbidden')}]]) {
  assert.strictEqual((await run(unavailableFeedback, catalog, {sourceTool: 'mcp__formal_gates__program_source'}, ...helpers)).structuredContent, sameFeedback)
}
assert.equal(feedbackDrives, 2, 'each explicit invocation returns the original pending feedback exactly once')
console.log('PASS: complete root and child feedback boundaries retained without hidden output, automatic reconsumption or helper requirements')

const signedInterruption = {actionId: 'original-termination', payloadDigest: 'sha256:original', native: {reference: {provider: 'codex', session: 'original-child'}, target: '/root/original-child'}}
const mixedBoundary = {children: [{hostActions: [signedInterruption]}, sameFeedback], hostWorkers: [worker('waiting')]}
let interruptionDrives = 0
const interruptionOrder = []
const interruptionTools = {...tools,
  configured_native__interrupt_agent: async input => {interruptionOrder.push(input); return {previous_status: 'running'}},
  configured_native__list_agents: async () => interruptionOrder.push('observe'),
  mcp__formal_gates__drive: async () => {interruptionOrder.push('drive'); return {structuredContent: interruptionDrives++ === 0 ? mixedBoundary : sameFeedback}},
}
assert.strictEqual((await run(interruptionTools, catalog, {sourceTool: 'mcp__formal_gates__program_source'}, () => {throw new Error('hidden output forbidden')}, async () => {throw new Error('yield forbidden')})).structuredContent, sameFeedback)
assert.deepEqual(interruptionOrder, ['drive', {target: '/root/original-child'}, 'observe', 'drive'])
interruptionDrives = 0
interruptionOrder.length = 0
const stillPending = await run({...interruptionTools, mcp__formal_gates__drive: async () => ({structuredContent: mixedBoundary})}, catalog, {sourceTool: 'mcp__formal_gates__program_source'})
assert.equal(stillPending.structuredContent, mixedBoundary, 'original pending action must remain until the consumer observes the actual terminal receipt')
assert.deepEqual(interruptionOrder, [{target: '/root/original-child'}, 'observe'], 'previous_status is not a stop receipt and must not trigger repeated interrupts or forward work')
const laterInterruption = {...signedInterruption, actionId: 'another-original-termination', payloadDigest: 'sha256:another', native: {reference: {provider: 'codex', session: 'later-child'}, target: '/root/later-child'}}
const pendingViews = [
  {children: [{hostActions: [signedInterruption]}]},
  {children: [{hostActions: [signedInterruption]}, {hostActions: [laterInterruption]}, sameFeedback]},
]
const bothPending = pendingViews[1]
interruptionOrder.length = 0
const observationInputs = []
assert.equal((await run({...interruptionTools, mcp__formal_gates__drive: async input => {observationInputs.push(input); return {structuredContent: pendingViews.shift() ?? bothPending}}}, catalog, {sourceTool: 'mcp__formal_gates__program_source'})).structuredContent, bothPending)
assert.deepEqual(interruptionOrder, [{target: '/root/original-child'}, 'observe', {target: '/root/later-child'}, 'observe'], 'an earlier pending stop must not hide another child signed stop or trigger duplicate interrupts')
const observation = action => ({actionId: action.actionId, payloadDigest: action.payloadDigest, reference: action.native.reference})
assert.deepEqual(observationInputs.map(input => input.source.observeInterruptions), [undefined, [observation(signedInterruption)], [observation(signedInterruption), observation(laterInterruption)]])
assert.strictEqual(observationInputs[2].source.observeInterruptions[0].reference, signedInterruption.native.reference)
assert.strictEqual(observationInputs[2].source.observeInterruptions[1].reference, laterInterruption.native.reference)
for (const refusal of [new Error('interrupt cancelled'), {isError: true, content: [{type: 'text', text: 'interrupt refused'}]}]) {
  let drives = 0
  await assert.rejects(run({...interruptionTools,
    configured_native__interrupt_agent: async () => {if (refusal instanceof Error) throw refusal; return refusal},
    mcp__formal_gates__drive: async () => {drives++; return {structuredContent: mixedBoundary}},
  }, catalog, {sourceTool: 'mcp__formal_gates__program_source'}), /interrupt cancelled|interrupt refused/)
  assert.equal(drives, 1, 'interruption failure must not advance to feedback or forward work')
}
console.log('PASS: original signed interruption precedes feedback and forward work; pending and refusals retain original facts')

let finishObserver, observerEntered
const originalTerminal = new Promise(resolve => {finishObserver = resolve})
const waiting = new Promise(resolve => {observerEntered = resolve})
const followingBoundary = {boundary: 'ASK', run: {runId: 'original-run', questions: ['original-next-decision']}}
let continuousDrives = 0, continuousInterrupts = 0, returned = false
const continuous = run({...tools,
  configured_native__interrupt_agent: async input => {continuousInterrupts++; assert.deepEqual(input, {target: signedInterruption.native.target}); return {previous_status: 'running'}},
  mcp__formal_gates__drive: async input => {
    continuousDrives++
    if (continuousDrives === 1) return {structuredContent: {boundary: 'HOST_ACTION', hostActions: [signedInterruption]}}
    assert.equal(continuousDrives, 2, 'the driver must await the original observer without adding a polling loop')
    assert.deepEqual(input.source.observeInterruptions, [observation(signedInterruption)])
    assert.strictEqual(input.source.observeInterruptions[0].reference, signedInterruption.native.reference)
    observerEntered()
    await originalTerminal
    return {structuredContent: followingBoundary}
  },
}, catalog, {sourceTool: 'mcp__formal_gates__program_source'}).then(value => {returned = true; return value})
await waiting
assert.equal(returned, false, 'previous_status running must leave the program inside the original consumer wait')
finishObserver()
assert.equal((await continuous).structuredContent, followingBoundary)
assert.equal(continuousInterrupts, 1)
assert.equal(continuousDrives, 2)
console.log('PASS: exact signed observation command awaits the common consumer and continues to its next boundary')

const consumerOnlyViews = [
  {boundary: 'REVIEW_FEEDBACK', run: {runId: 'original-run', reviewFeedback: fullProduct}},
  {hostConfirmations: [{tool: 'confirm_control', arguments: {root: 'original-root', run: 3, candidate: 7, summary: 'Original reviewed plan'}}]},
  {boundary: 'COMPLETE'},
]
const consumerOnlyOrder = []
const consumerOnlyConfirmation = consumerOnlyViews[1].hostConfirmations[0]
const consumerOnlyComplete = consumerOnlyViews[2]
const consumerOnlyTools = {
  mcp__formal_gates__drive: async input => {
    consumerOnlyOrder.push('drive')
    assert.deepEqual(input, {root: 'original-root', run: 3, source: {transport: 'codex-code-mode'}})
    return {structuredContent: consumerOnlyViews.shift()}
  },
  mcp__formal_gates__confirm_control: async input => {
    assert.strictEqual(input, consumerOnlyConfirmation.arguments)
    consumerOnlyOrder.push('confirm')
    return {structuredContent: {status: 'ACCEPTED'}}
  },
}
assert.equal((await run(consumerOnlyTools, [...consumerCatalog, {name: 'mcp__formal_gates__confirm_control'}], {sourceTool: 'mcp__formal_gates__program_source', root: 'original-root', run: 3})).structuredContent.boundary, 'REVIEW_FEEDBACK')
assert.deepEqual(consumerOnlyOrder, ['drive'])
assert.strictEqual((await run(consumerOnlyTools, [...consumerCatalog, {name: 'mcp__formal_gates__confirm_control'}], {sourceTool: 'mcp__formal_gates__program_source', root: 'original-root', run: 3})).structuredContent, consumerOnlyComplete)
assert.deepEqual(consumerOnlyOrder, ['drive', 'drive', 'confirm', 'drive'])
console.log('PASS: original feedback returns before a separately invoked same-service continuation')

const callTimeout = 'tool call error: tool call failed for `configured/drive`\nCaused by: timed out awaiting tools/call after 300s'
const occupiedConsumer = 'tool call error: tool call failed for `configured/drive`\nCaused by: a native confirmation is pending; retry this request after it finishes'
for (const thrown of [false, true]) {
  const attempts = []
  const restrictions = []
  const waits = [callTimeout, occupiedConsumer, callTimeout]
  const terminal = {boundary: 'COMPLETE', run: {runId: 'original-run'}}
  const consumer = {mcp__formal_gates__drive: async input => {
    attempts.push(input)
    restrictions.push(input.replyRecoveryOnly)
    const message = waits.shift()
    if (!message) return {structuredContent: terminal}
    if (thrown) throw new Error(message)
    return {isError: true, content: [{type: 'text', text: message}]}
  }}
  assert.strictEqual((await run(consumer, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original-root', run: 3})).structuredContent, terminal)
  assert.equal(attempts.length, 4)
  assert.ok(attempts.every(input => input === attempts[0]), 'communication recovery must reuse the exact original consumer request')
  assert.deepEqual(restrictions, [undefined, true, true, true], 'only communication recovery may restrict the existing invocation')
}
for (const message of [
  'native invocation failed: timed out awaiting tools/call after 300s',
  'tool call error: host cancelled the request',
  'tool call error: native confirmation declined',
  occupiedConsumer,
]) {
  let calls = 0
  await assert.rejects(run({mcp__formal_gates__drive: async () => {
    calls++
    return {isError: true, content: [{type: 'text', text: message}]}
  }}, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source'}), error => error.message === message)
  assert.equal(calls, 1, 'business failures and explicit cancellation must not be automatically retried')
}
console.log('PASS: transport timeout resumes the same consumer without a task deadline, while business failures and cancellation remain visible')

for (const message of ['tool call error: host cancelled the request', 'original worker failed']) {
  let calls = 0
  await assert.rejects(run({mcp__formal_gates__drive: async () => {
    calls++
    return {isError: true, content: [{type: 'text', text: calls === 1 ? callTimeout : message}]}
  }}, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source'}), error => error.message === message)
  assert.equal(calls, 2, 'reconnecting must not suppress a later real failure or cancellation')
}
const parallelRequests = new Map()
await Promise.all([1, 2].map(runId => run({mcp__formal_gates__drive: async input => {
  const requests = parallelRequests.get(runId) ?? []
  requests.push(input)
  parallelRequests.set(runId, requests)
  return requests.length === 1 ? {isError: true, content: [{type: 'text', text: callTimeout}]} : {structuredContent: {boundary: 'COMPLETE', run: {runId}}}
}}, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source', run: runId})))
for (const [runId, requests] of parallelRequests) {
  assert.equal(requests.length, 2)
  assert.strictEqual(requests[0], requests[1])
  assert.equal(requests[0].run, runId, 'parallel recovery must not cross consumer identities')
}
console.log('PASS: reconnection preserves later cancellation and failures, with independent original requests for parallel consumers')

for (const target of ['drive', 'confirm_control']) {
  const restrictions = []
  const missing = {isError: true, content: [{type: 'text', text: 'USER_INPUT_UNAVAILABLE: original pending work retained'}]}
  const tools = {[`mcp__formal_gates__${target}`]: async request => {
    restrictions.push(request.replyRecoveryOnly)
    if (restrictions.length === 1) throw new Error(callTimeout)
    return missing
  }}
  if (target === 'confirm_control') tools.mcp__formal_gates__drive = async () => { throw new Error('a selected confirmation must not drive another operation') }
  const catalog = [...consumerCatalog, {name: 'mcp__formal_gates__confirm_control'}]
  const selection = {sourceTool: 'mcp__formal_gates__program_source', root: 'original', ...(target === 'confirm_control' ? {candidate: 7} : {})}
  await assert.rejects(run(tools, catalog, selection), /USER_INPUT_UNAVAILABLE/)
  assert.deepEqual(restrictions, [undefined, true], 'an unavailable accepted reply must stop automatic continuation')
  const actual = {isError: false, structuredContent: {boundary: 'USER_REPLY', userReply: {accepted: true}}}
  tools[`mcp__formal_gates__${target}`] = async request => {
    assert.equal(request.replyRecoveryOnly, undefined, 'a new explicit operation cannot inherit another invocation restriction')
    return actual
  }
  assert.strictEqual(await run(tools, catalog, selection), actual)
}
console.log('PASS: timeout reconnect only recovers accepted input; unavailable input stops, and new explicit operations remain independent')

for (const rejected of [false, true]) {
  for (const nested of [false, true]) {
    const reply = {runId: 'original', requestId: 'original-request', choice: rejected ? 'CANCEL' : 'CONFIRM', reason: '  原样补充\n保留空格。  ', accepted: !rejected, ...(rejected ? {} : {eventId: 'original-event'})}
    const current = {boundary: rejected ? 'BLOCKED' : 'USER_REPLY', userReply: reply, ...(rejected ? {error: 'Original decision was not accepted'} : {})}
    const view = nested ? {boundary: 'USER_REPLY', children: [current], hostWorkers: [worker('must-not-dispatch')]} : {...current, hostWorkers: [worker('must-not-dispatch')]}
    const response = rejected ? {isError: true, structuredContent: view, content: [{type: 'text', text: 'Original decision was not accepted'}]} : {isError: false, structuredContent: view}
    let calls = 0
    const bridge = {mcp__formal_gates__drive: async () => {calls++; return response}}
    assert.strictEqual(await run(bridge, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source'}), response)
    assert.equal(calls, 1, 'a current user reply must return before another consumer call or child dispatch')
    for (const projected of [false, true]) {
      let confirms = 0
      let drives = 0
      const controls = {mcp__formal_gates__confirm_control: async () => {confirms++; return response}, mcp__formal_gates__drive: async () => {drives++; return {structuredContent: {hostConfirmations: [{tool: 'confirm_control', arguments: materialArguments}]}}}}
      assert.strictEqual(await run(controls, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', ...(projected ? {} : {candidate: 7, root: 'original', run: 2})}), response)
      assert.equal(confirms, 1)
      assert.equal(drives, projected ? 1 : 0, 'confirmation replies must return unchanged, including their original error fact')
    }
  }
}
console.log('PASS: exact current native replies, accepted and unaccepted, return before continuation without changing the original response')

// A continuation selects the next interaction; it does not certify text or approve a decision.
const routeSource = {runId: 'original-run', request: 'original-request', revision: 'original-revision'}
for (const projected of [false, true]) {
  for (const status of [undefined, false, true]) {
    const previous = { ...(status === undefined ? {} : {isError: status}), structuredContent: {boundary: 'HOST_FEEDBACK', feedbackSources: [routeSource]} }
    let calls = 0
    const boundary = {isError: false, structuredContent: {boundary: 'USER_REPLY', userReply: {choice: 'CONFIRM', accepted: true}}}
    const bridge = {mcp__formal_gates__drive: async input => {
      calls++
      assert.deepEqual(input.presentation, [{source: routeSource}])
      assert.equal(input.feedback, undefined)
      return boundary
    }, mcp__formal_gates__confirm_control: async input => {
      calls++
      assert.deepEqual(input.presentation, [{source: routeSource}])
      assert.equal(input.candidate, 7)
      return boundary
    }}
    assert.strictEqual(await run(bridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', root: 'original', run: 1, ...(projected ? {candidate: 7} : {}), feedback: previous, presentation: [{source: 1, problem: 'not checked', fix: 'not checked'}]}), boundary)
    assert.equal(calls, 1)
  }
}
{
  const childSource = {runId: 'second-child', request: 'child-request', revision: 'current'}
  const previous = {structuredContent: {boundary: 'WAITING', children: [
    {boundary: 'HOST_FEEDBACK', feedbackSources: [routeSource]},
    {boundary: 'REVIEW_FEEDBACK', feedbackSources: [childSource]},
  ]}}
  const response = {structuredContent: {boundary: 'USER_REPLY'}}
  const bridge = {mcp__formal_gates__drive: async input => {
    assert.deepEqual(input.presentation, [{source: childSource}])
    return response
  }}
  assert.strictEqual(await run(bridge, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source', feedback: previous, presentation: [{source: 2}]}), response)
}
{
  const feedback = {isError: false, structuredContent: {boundary: 'HOST_FEEDBACK', feedback: 'Current problem and remedy'}}
  let calls = 0
  const bridge = {mcp__formal_gates__drive: async input => {calls++; assert.equal(input.presentation, undefined); return feedback}}
  assert.strictEqual(await run(bridge, consumerCatalog, {sourceTool: 'mcp__formal_gates__program_source'}), feedback)
  assert.equal(calls, 1)
}
{
  const feedback = {isError: false, structuredContent: {boundary: 'HOST_FEEDBACK', feedback: 'Next original problem'}}
  let drives = 0, confirmations = 0
  const bridge = {mcp__formal_gates__drive: async input => {
    drives++
    if (drives === 1) {
      assert.deepEqual(input.presentation, [{source: routeSource}])
      return {structuredContent: {boundary: 'HOST_CONFIRMATION', hostConfirmations: [{tool: 'confirm_control', arguments: materialArguments}]}}
    }
    assert.equal(input.presentation, undefined, 'one continuation cannot skip the next feedback')
    return feedback
  }, mcp__formal_gates__confirm_control: async input => {
    confirmations++
    assert.deepEqual(input.presentation, [{source: routeSource}])
    return {structuredContent: {acceptance: {status: 'ACCEPTED'}}}
  }}
  assert.strictEqual(await run(bridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', feedback: {structuredContent: {boundary: 'HOST_FEEDBACK', feedbackSources: [routeSource]}}, presentation: [{source: 1}]}), feedback)
  assert.equal(drives, 2)
  assert.equal(confirmations, 1)
}
console.log('PASS: continuation is host-independent, is never user approval, and cannot skip the next feedback')

{
  const replySource = {kind: 'native-reply', runId: 'original-run', requestId: 'original-request', replyDigest: 'original-reply'}
  const previous = {structuredContent: {boundary: 'USER_REPLY', feedbackSources: [replySource], userReply: {accepted: false, delivery: 'unknown'}}}
  let drives = 0
  const bridge = {mcp__formal_gates__drive: async input => {
    drives++
    assert.deepEqual(input.presentation, [{source: replySource}])
    if (drives === 1) return {structuredContent: {boundary: 'HOST_CONFIRMATION', feedbackSources: [replySource], hostConfirmations: [{tool: 'confirm_control', arguments: materialArguments}]}}
    return {structuredContent: {boundary: 'WAIT', feedbackSources: [replySource]}}
  }, mcp__formal_gates__confirm_control: async input => {
    assert.deepEqual(input.presentation, [{source: replySource}])
    return {structuredContent: {acceptance: {status: 'ACCEPTED'}}}
  }}
  const response = await run(bridge, confirmationCatalog, {sourceTool: 'mcp__formal_gates__program_source', feedback: previous, presentation: [{source: 1}]})
  assert.equal(drives, 2)
  assert.deepEqual(response.structuredContent.feedbackSources, [replySource])
}
console.log('PASS: an explicit unknown-reply route survives native work without becoming approval')
