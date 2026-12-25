import { createHash } from 'node:crypto'
import { mkdirSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const digest = body => 'sha256:' + createHash('sha256').update(body).digest('hex')

// The reverse launch and workspace tools consume the same issued request and material.
export function writeNativeChildStart({execution, actionId, parent, locator, directory, workspace, choice, prompt, root = workspace, nativeCommands = false}) {
  mkdirSync(directory, {recursive: true})
  const {runId, attemptId} = execution
  const readOnly = !nativeCommands
  const path = join(directory, 'material.json')
  const input = {pending: {actionId, attemptId}, validation: {workspace: {path: workspace}}}
  const materialBody = JSON.stringify({input, prompt, readOnly})
  writeFileSync(path, materialBody)
  const material = {actionId, attemptId, path, digest: digest(materialBody), readOnly}
  const engine = {root, runId, execution, workerMaterial: material}
  const request = {provider: 'dsh', workspace, read_only: readOnly, model: choice.model,
    reasoning_effort: choice.reasoningEffort, prompt, nativeCommands, engine}
  const requestBody = JSON.stringify(request)
  writeFileSync(join(directory, 'native-request.json'), requestBody)
  return {operation: 'start', provider: 'deepseek-harness', execution, parent, locator, directory, workspace, readOnly, choice,
    material, request, requestDigest: digest(requestBody)}
}
