// Preserve original MCP outcomes and reply identity through the native SDK.
import assert from 'node:assert/strict'
import {pathToFileURL} from 'node:url'
import {readFileSync, writeFileSync, readdirSync} from 'node:fs'
import {dirname,basename,join} from 'node:path'
const [base, wire] = process.argv.slice(2)
const load = name => import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
import { createDshSession, loadDshPlugin, mountDshSDKTools, mountDshSessions } from './dsh_plugin_fixture.mjs'

const pluginURL = process.env.FORMAL_GATES_DSH_RESULT_PLUGIN
const {apply} = await (pluginURL ? import(pluginURL) : loadDshPlugin())
const {Context} = await load('cordis')
const {SystemPrompt} = await load('dsh-system-prompt')
const {SessionQueryEngine} = await load('dsh-session-query')
const {createScope} = await load('dsh-scope')
const {createUserMessage} = await load('dsh-llm')
const ctx = new Context()
new SystemPrompt(ctx, SystemPrompt.Config({}))
await mountDshSessions(ctx, load)
const session = await createDshSession(ctx, 'result-session', {cwd:'/original-project'})
session.append('turn/start', {turn:0})
new SessionQueryEngine(ctx)
const {tools, batchAPI} = await mountDshSDKTools(ctx, load)
const agent = {ctx, session}
const plugin = ctx.plugin({apply: owner => apply(owner, {provider:'deepseek-harness'})})
for(let i=0; !tools.get('ordinary',agent) && i<200; i++) await new Promise(resolve=>setTimeout(resolve,10))
assert(tools.get('ordinary',agent))
const originalContext = createUserMessage({source:{kind:'fixture-result'},content:[{type:'text',text:'Original nested error feedback'}]})
ctx.on('tools/execute', async (exec, next) => {
  const result = await next()
  return exec.callId === 'worker-workspace-error' ? {...result, additionalContexts:[originalContext]} : result
})

const observations = []
async function invoke(name, operation, outcome, suffix='') {
  const token = `${name}-${operation}-${outcome}${suffix}`
  const args = {operation,outcome,token}
  const signal = new AbortController().signal
  let result
  if(batchAPI) {
    const batch = await tools.execute({calls:[{type:'tool-call',id:token,name,arguments:JSON.stringify(args)}],agent,signal})
    assert.equal(batch.results.length,1)
    assert.equal(batch.results[0].callId,token)
    result = batch.results[0].result
  } else {
    result = await tools.execute({callId:token,name,arguments:args,agent,signal})
  }
  let original
  for(const file of readdirSync(dirname(wire)).filter(file=>file.startsWith(basename(wire)+'-') && file.endsWith('-in.jsonl'))) {
    const request = readFileSync(join(dirname(wire),file),'utf8').trim().split('\n').map(JSON.parse).find(row=>row.params?._meta?.['formal-gates/call-id']===token)
    if(!request) continue
    const response = readFileSync(join(dirname(wire),file.replace('-in.jsonl','-out.jsonl')),'utf8').trim().split('\n').map(JSON.parse).find(row=>row.id===request.id)
    original = {request,...response}
  }
  assert(original,JSON.stringify({name,operation,outcome,token,result}))
  observations.push({name,operation,outcome,token,original,result,presentation:tools.get(name,agent).presentResult(args,result)})
}
for(const operation of ['workspace','input','submit']) {
  await invoke('worker',operation,'success')
  await invoke('worker',operation,'error')
}
await invoke('ordinary','read','success')
await invoke('ordinary','read','error')
await invoke('worker','submit_semantics','error')
await invoke('worker','submit','success','-retry')
await Promise.all([invoke('worker','workspace','error','-parallel'),invoke('ordinary','read','error','-parallel')])
await invoke('ordinary','read','protocol')
if(process.env.FORMAL_GATES_DSH_RESULT_OUTPUT) writeFileSync(process.env.FORMAL_GATES_DSH_RESULT_OUTPUT,JSON.stringify(observations,null,2))

for(const row of observations) {
  const {result,original,outcome,token,operation} = row
  assert.equal(original.request.params._meta['formal-gates/owner'].session,'result-session')
  assert.equal(original.request.params.arguments.token,token)
  if(token==='worker-workspace-error') assert.deepEqual(result.additionalContexts,[originalContext])
  assert.equal(result.isError,outcome!=='success',JSON.stringify(row))
  if(original.error) {
    assert(outcome==='protocol' || token.endsWith('-parallel'))
    if(outcome==='protocol') assert.match(result.error.message,/json: unsupported type: chan int/)
    assert.equal(result.error.message,original.error.message)
    assert.equal(result.meta,undefined)
    continue
  }
  assert.equal(original.result.isError,outcome==='error')
  const value = outcome==='error' ? result.meta : result.value
  assert.deepEqual(value,original.result)
  assert.deepEqual(row.presentation.content,original.result.content)
  assert.deepEqual(result.content,value.content,'the model reads the text alone')
  if(value.structuredContent) {
    assert.equal(value.structuredContent.token,token)
    assert.equal(value.structuredContent.caller,'result-session')
    assert.equal(value.structuredContent.operation,operation)
    assert.equal(value.structuredContent.userReply.reason,'  原话\n保留空白  ')
    assert.equal(value.structuredContent.submitted,operation==='submit' && outcome==='success')
  } else assert(token.endsWith('-parallel'))
  if(outcome==='error') {
    assert.equal(result.value,undefined)
    assert.equal(result.error.message,original.result.content.map(block=>block.text).join('\n'))
  }
}
const scope = createScope(ctx,agent)
agent.ctx = scope.ctx
const unrelated = {isError:true,content:[{type:'text',text:'ordinary business value'}]}
const override = {name:'ordinary',parameters:{type:'object'},output:{schema:{type:'object'},render:()=>[]},execute:async()=>unrelated}
scope.ctx.tools.register(override)
assert.equal(tools.get('ordinary',agent),override)
const shadowed = batchAPI
  ? (await tools.execute({calls:[{type:'tool-call',id:'scoped-business-value',name:'ordinary',arguments:'{}'}],agent,signal:new AbortController().signal})).results[0].result
  : await tools.execute({callId:'scoped-business-value',name:'ordinary',arguments:{},agent,signal:new AbortController().signal})
assert.equal(shadowed.isError,false)
assert.deepEqual(shadowed.value,unrelated)
await scope.dispose()
await plugin.dispose()
console.log(`PASS ${observations.length} native MCP outcomes retain original reply, identity, protocol errors and retry success`)
