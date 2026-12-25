// Execute invalid and valid semantic operations through the actual worker CLI.
import assert from 'node:assert/strict'
import {readFileSync} from 'node:fs'
import {pathToFileURL} from 'node:url'
import { createDshSession, loadDshPlugin, mountDshSDKTools, mountDshSessions } from './dsh_plugin_fixture.mjs'

const {apply} = await loadDshPlugin()
const [base,input] = process.argv.slice(2)
const {root,reference:ref} = JSON.parse(readFileSync(input,'utf8'))
const load = name=>import(pathToFileURL(`${base}/@deepseek-ai/${name}/lib/index.js`).href)
const {Context} = await load('cordis')
const {SystemPrompt} = await load('dsh-system-prompt')
const {SessionQueryEngine} = await load('dsh-session-query')
const ctx = new Context()
new SystemPrompt(ctx, SystemPrompt.Config({}))
await mountDshSessions(ctx, load)
new SessionQueryEngine(ctx)
const parent = {id:ref.parent,ctx,session:await createDshSession(ctx, ref.parent, {cwd:root})}
const session = await createDshSession(ctx, ref.session, {cwd:root,parentSession:ref.parent,origin:'subagent'})
session.append('turn/start',{turn:0})
const get = ctx.get.bind(ctx)
const agent = {id:ref.session,session,ctx:{effect:ctx.effect.bind(ctx),get(name) {
  if(name==='agents') return {get:id=>id===parent.id?parent:undefined}
  return get(name)
}}}
ctx.get = name=>name==='sessionPersistence'?{locate:header=>({path:header.id===ref.session?ref.transcript:''})}:get(name)
const {tools, batchAPI} = await mountDshSDKTools(ctx, load)
const plugin = ctx.plugin({apply: owner => apply(owner, {provider:'deepseek-harness'})})
for(let i=0; !tools.get('worker',agent) && i<200; i++) await new Promise(resolve=>setTimeout(resolve,10))
assert(tools.get('worker',agent))
async function invoke(operation,id,argumentsValue) {
  const args = {
    root,
    operation,
    ...(argumentsValue === undefined ? {} : {arguments:argumentsValue}),
  }
  const signal = new AbortController().signal
  const result = batchAPI
    ? (await tools.execute({calls:[{type:'tool-call',id,name:'worker',arguments:JSON.stringify(args)}],agent,signal})).results[0].result
    : await tools.execute({callId:id,name:'worker',arguments:args,agent,signal})
  console.log(JSON.stringify({operation,id,result}))
  return result
}
const error = await invoke('submit_semantics','original-invalid-operation')
assert.equal(error.isError,true,JSON.stringify(error))
assert.equal(error.error.message,'unknown worker operation submit_semantics')
assert.equal(error.value,undefined)
assert.equal(error.meta.isError,true)
assert.deepEqual(error.content,error.meta.content)
for(const id of ['original-submit','repeated-submit']) {
  const submitted = await invoke('submit',id,{findings:[]})
  assert.equal(submitted.isError,false,JSON.stringify(submitted))
  assert.equal(submitted.value.isError,false)
  assert.equal(JSON.parse(submitted.value.content[0].text).submitted,true)
}
console.log('PASS actual invalid operation is native failure and both real semantic submissions remain success')
await plugin.dispose()
