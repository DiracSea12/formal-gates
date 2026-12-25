// DSH-native workspace tool registration, policy and original source evidence.
import { AsyncLocalStorage } from 'node:async_hooks'
import { randomUUID } from 'node:crypto'
import { appendFileSync, writeFileSync, renameSync, readFileSync, existsSync } from 'node:fs'
import { join, isAbsolute } from 'node:path'
import { spawn } from 'node:child_process'
export const name = 'formal-gates-harness-native'
export const inject = ['tools', 'agentDefaultModel']
export function apply(ctx, config) {
  if (!isAbsolute(config.directory) || typeof config.read_only !== 'boolean') {
    throw new Error('Invalid harness native configuration')
  }
  const { provider, model, reasoningEffort } = ctx.agentDefaultModel.currentSelection()
  writeFileSync(join(config.directory, 'native-default-selection.json'), JSON.stringify({ provider, model, reasoningEffort }), { mode: 0o600 })
  let owner
  let claimed
  if (config.question_endpoint) {
    const call = new AsyncLocalStorage()
    ctx.on('tools/execute', (execution, next) => call.run(execution.callId, next))
    ctx.on('user-questions/request', async (request, next) => {
      if (!claimed || request.agent !== owner || request.questions.some(question => question.intent?.kind === 'approval')) {
        return next()
      }
      // The legacy tool supplies neither a wait identity nor a call id to the answerer.
      const toolCallId = request.wait?.callId ?? call.getStore()
      const response = await invokeNative(config, 'native-interaction', {
        ...claimed, requestId: randomUUID(), toolCallId, questions: request.questions,
      }, request.signal)
      if (response.cancelled) {
        throw Object.assign(new Error('The user dismissed the DSH question'), { name: 'UserQuestionError', code: 'ASK_CANCELLED' })
      }
      return response
    })
  }
  let toolPolicy
  if (config.managed_tools) {
    if (!isAbsolute(config.executable) || !Array.isArray(config.tools)) {
      throw new Error('Native workspace tool requires its executable and schema')
    }
    let previous = Promise.resolve()
    const unregister = config.tools.map(tool => ctx.tools.register({
      name: tool.name,
      description: tool.description,
      parameters: tool.inputSchema,
      output: {
        schema: { type: 'object' },
        render(_args, result) {
          return [{ type: 'text', text: JSON.stringify(result) }]
        },
      },
      execute(args, exec) {
        const turn = exec?.agent === owner ? claimed : undefined
        const call = previous.then(() => invokeTool(config, tool.name, args, turn, exec?.callId, exec?.signal))
        previous = call.catch(() => {})
        return call
      },
    }))
    if (config.native_commands) {
      ctx.on('tools/pre-execute', async (execution, next) => {
        const argumentsValue = typeof execution.arguments === 'string' ? JSON.parse(execution.arguments) : execution.arguments
        await invokeNative(config, 'native-write', {
          tool_name: execution.name, tool_input: argumentsValue, tool_use_id: execution.callId,
          cwd: execution.agent?.session?.header?.cwd ?? process.cwd(),
        })
        return next()
      })
    }
    const allowed = new Set([...config.tools.map(tool => tool.name), 'ask_user_question'])
    const unguard = config.native_commands ? () => {} : ctx.tools.guard(execution => allowed.has(execution.name) ? undefined : 'Issued action uses the registered workspace tool')
    ctx.effect(() => () => {
      unguard()
      unregister.forEach(remove => remove())
    })
    toolPolicy = agent => {
      const visible = typeof ctx.tools.getAll === 'function' ? ctx.tools.getAll(agent) : ctx.tools.schemas(agent)
      const tools = visible.map(tool => tool.name)
      if (!config.native_commands) {
        agent.ctx.tools.restrict({ allow: [...allowed] })
      }
      return { read_only: config.read_only, available: tools, allowed: config.native_commands ? tools : tools.filter(name => allowed.has(name)) }
    }
  }
  if (toolPolicy || config.read_only || config.permissions) {
    if ((config.read_only || config.permissions) && !ctx.get('sandboxPolicy')) {
      throw new Error('DSH_PERMISSION_UNAVAILABLE: the role requires the native sandbox policy')
    }
    ctx.on('agent/created', ({ agent }) => {
      const session = agent.session
      const expected = config.permissions && !session.header.parentSession ? config.permissions : undefined
      const sandbox = config.read_only || expected ? agent.ctx.get('sandboxPolicy') : undefined
      if (config.read_only && !expected?.resume && sandbox.overrideOf(session) !== 'read-only') {
        session.append('sandbox/mode', { mode: 'read-only' })
      }
      const policy = toolPolicy?.(agent)
      if (config.permissions && !expected) return
      let permissions
      if (expected) {
        const approval = agent.ctx.get('approval')
        const presets = agent.ctx.get('permissionPresets')
        const unlockRole = expected.unlockRole && sandbox.resolve({ session }).mode === 'read-only' && approval.effectivePolicy(session) === expected.approval
        if (!expected.resume || unlockRole) {
          if (sandbox.resolve({ session }).mode !== expected.sandbox) {
            session.append('sandbox/mode', { mode: expected.sandbox })
          }
          if (approval.effectivePolicy(session) !== expected.approval) {
            session.append('approval/policy', { policy: expected.approval })
          }
        }
        if (presets.current(session) === 'auto') {
          throw new Error('DSH_PERMISSION_UNAVAILABLE: automatic approval review differs from the signed policy')
        }
        permissions = { launch: expected.launch, session: session.id, sandbox: sandbox.resolve({ session }).mode, approval: approval.effectivePolicy(session) }
      }
      if (policy || permissions) {
        writeFileSync(join(config.directory, 'tool-policy.json'), JSON.stringify({ ...policy, permissions }), { mode: 0o600 })
      }
    })
  }
  ctx.on('agent/inbox/claimed', ({ agent, message, turn }) => {
    // identity.json is written from the ACP create response before the
    // prompt. Never infer the root from whichever child emits an event first.
    const identityPath = join(config.directory, 'identity.json')
    if (message.source?.kind !== 'user' || !existsSync(identityPath)) {
      return
    }
    const identity = JSON.parse(readFileSync(identityPath, 'utf8')).identity
    if (agent.session.header.id !== identity || owner && owner !== agent) {
      return
    }
    owner = agent
    claimed = { sessionId: identity, inputId: message.id, turn }
    const located = ctx.get('sessionPersistence')?.locate(agent.session.header)
    const info = { ...claimed, content: message.content, transcriptPath: typeof located?.path === 'string' ? located.path : '' }
    const event = { type: 'agent/inbox/claimed', data: { inputId: message.id, turn, content: message.content } }
    appendFileSync(join(config.directory, 'session-events.jsonl'), JSON.stringify({ sessionId: identity, event }) + '\n', { mode: 0o600 })
    const path = join(config.directory, 'native-source.json')
    writeFileSync(path + '.tmp', JSON.stringify(info), { mode: 0o600 })
    renameSync(path + '.tmp', path)
  })
  ctx.on('session/event', (session, event) => {
    if (session !== owner?.session) {
      return
    }
    if (event.type !== 'compaction/summary' && event.data?.turn !== claimed.turn) {
      return
    }
    if (!['assistant/message', 'assistant/attempt', 'turn/end', 'compaction/summary'].includes(event.type)) {
      return
    }
    appendFileSync(join(config.directory, 'session-events.jsonl'), JSON.stringify({ sessionId: claimed.sessionId, event }) + '\n', { mode: 0o600 })
  })
  ctx.provide('harnessNativeReady', true)
}

function invokeTool(config, name, args, turn, callId, signal) {
  const params = { name, arguments: args }
  if (turn) params._meta = { 'formal-gates/native-turn': turn, 'formal-gates/native-call': callId }
  return invokeNative(config, 'native-tools', { jsonrpc: '2.0', id: 1, method: 'tools/call', params }, name === 'run_command' ? signal : undefined)
}

function invokeNative(config, command, payload, signal) {
  return new Promise((resolve, reject) => {
    const argument = command === 'native-interaction' ? config.question_endpoint : config.directory
    const child = spawn(config.executable, ['harness', command, argument], { stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true, signal })
    const output = []
    const errors = []
    let failed
    const waitsForController = command === 'native-tools' && payload.params.name === 'run_command'
    child.stdout.on('data', chunk => {
      output.push(chunk)
      if (waitsForController && chunk.includes(10)) child.stdin.end()
    })
    child.stderr.on('data', chunk => errors.push(chunk))
    child.on('error', error => {
      failed = error
    })
    child.on('close', code => {
      if (failed) {
        reject(failed)
        return
      }
      if (code !== 0) {
        reject(new Error(Buffer.concat(errors).toString('utf8')))
        return
      }
      try {
        const reply = JSON.parse(Buffer.concat(output).toString('utf8'))
        if (reply.error || reply.result?.isError) {
          throw new Error(reply.error?.message ?? reply.result?.content?.[0]?.text)
        }
        resolve(command === 'native-tools' ? JSON.parse(reply.result.content[0].text) : reply)
      } catch (error) {
        reject(error)
      }
    })
    child.stdin.on('error', reject)
    if (waitsForController) child.stdin.write(JSON.stringify(payload) + '\n')
    else child.stdin.end(JSON.stringify(payload) + '\n')
  })
}
