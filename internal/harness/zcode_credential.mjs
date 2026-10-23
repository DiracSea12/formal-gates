// Read one account provider's request credential out of the host's own store.
//
// The ZCode app-server does not resolve account credentials by itself. In host
// mode its provider runtime headers port (bundle: createProviderRuntimeHeadersPort)
// always reports shouldRefreshBeforeModelRequest() === true, so before every model
// request the host asks its *client* for the request auth and throws when the
// reply carries none:
//
//     interaction/requestProviderRuntimeHeaders (requestId, sessionId, turnId,
//       workspace, modelSelection, providerId, accountAccess?, reason)
//     -> { headersApplied: true, requestAuth: { apiKey?, headers? } }
//
// A launcher that starts the app-server is that client, so it has to answer. The
// credential is the one the host already provisioned for this account; this file
// reads its local account material through the host's own cipher:
//
//     key = sha256(ZCODE_CREDENTIAL_SECRET
//                  || "zcode-credential-fallback:<platform>:<homedir>:<user>")
//     aes-256-gcm, text form "enc:v1:<iv b64url>.<tag b64url>.<ct b64url>"
//
// No keychain and no user interaction are involved, and a value the host stored in
// the clear is returned as it is.
//
// The current account comes from the provider identity or active desktop OAuth
// family and user-info ID. Supported credentials are retained account-provider
// API keys and native project access tokens resolved from that account's saved
// project-key location. Project tokens are obtained from the native endpoint
// with the existing login; this helper never writes the native credential store.
//
// stdout contains only the credential. Exit 3 means no matching credential;
// exit 4 means native credential resolution failed.
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFileSync } from 'node:child_process';

const PREFIX = 'enc:v1:';
const ACCOUNT_KEY_PREFIX = 'account-provider:coding-plan:';
const ACCOUNT_KEY_SUFFIX = ':api-key';
const IDENTITY_SEPARATOR = ':account:';
const OAUTH_ACTIVE_PROVIDER_KEY = 'oauth:active_provider';
const oauthUserInfoKey = (family) => `oauth:${family}:user_info`;

const providerId = (process.argv[2] || '').trim();
if (!providerId) {
  process.stderr.write('usage: zcode_credential.mjs <providerId> [storeFile] [accountType]\n');
  process.exit(2);
}
const accountType = (process.argv[4] || '').trim();
const storeFile = process.argv[3] || process.env.FORMAL_GATES_ZCODE_CREDENTIALS
  || path.join(os.homedir(), '.zcode', 'v2', 'credentials.json');

function credentialSecret() {
  const configured = (process.env.ZCODE_CREDENTIAL_SECRET || '').trim();
  if (configured) return configured;
  let user = 'unknown';
  try { user = os.userInfo().username; } catch { /* the host falls back too */ }
  return ['zcode-credential-fallback', os.platform(), os.homedir(), user].join(':');
}

function decrypt(value) {
  if (!value.startsWith(PREFIX)) return value;
  const [iv, tag, ciphertext] = value.slice(PREFIX.length).split('.');
  if (!iv || !tag || !ciphertext) throw new Error('invalid ciphertext format');
  const key = crypto.createHash('sha256').update(credentialSecret()).digest();
  const decipher = crypto.createDecipheriv('aes-256-gcm', key, Buffer.from(iv, 'base64url'));
  decipher.setAuthTag(Buffer.from(tag, 'base64url'));
  return Buffer.concat([decipher.update(Buffer.from(ciphertext, 'base64url')), decipher.final()])
    .toString('utf8');
}

async function projectCredential(identity) {
  const script = process.argv[5] || '';
  const mode = process.argv[6] || '';
  if (!script || !mode) return '';
  const family = decrypt(store[OAUTH_ACTIVE_PROVIDER_KEY] || '').trim();
  if (family !== accountType) return '';
  const user = JSON.parse(decrypt(store[oauthUserInfoKey(family)] || '{}'));
  if (String(user.id ?? '') !== identity) return '';
  const setting = JSON.parse(fs.readFileSync(path.join(path.dirname(storeFile), 'setting.json'), 'utf8'));
  if (setting.providerFamilyDomain !== family
      || setting.providerFamilyConnectionSelections?.[family]?.kind !== mode) return '';
  const login = decrypt(store[`oauth:${family}:access_token`] || '').trim().replace(/^Bearer\s+/i, '');
  if (!login) return '';
  const locations = [];
  for (const [key, value] of Object.entries(store)) {
    if (!key.startsWith('project-key-location:v1:')) continue;
    const scope = JSON.parse(decodeURIComponent(key.slice('project-key-location:v1:'.length)));
    if (!Array.isArray(scope) || scope.length !== 6 || scope[1] !== family
        || String(scope[2]) !== identity || scope[4] !== 1) continue;
    const team = scope[3];
    if (mode === 'team-coding-plan' ? !team : team != null) continue;
    if (mode !== 'team-coding-plan' && scope[5] !== 'non-team') continue;
    const origin = new URL(scope[0]).origin;
    const location = JSON.parse(decrypt(value));
    if (![location.organizationId, location.projectId, location.apiKeyId]
      .every(value => typeof value === 'string' && value.trim())) continue;
    if (team && (location.organizationId !== team.organizationId || location.projectId !== team.projectId)) continue;
    locations.push({ origin, ...location });
  }
  // Several project scopes must never select an arbitrary account or project.
  if (locations.length !== 1) return '';
  const location = locations[0];
  const versionText = execFileSync(process.execPath, [script, '--version'], {
    encoding: 'utf8', timeout: 15000, stdio: ['ignore', 'pipe', 'ignore'], windowsHide: true,
  }).trim();
  const version = versionText.match(/(?:^|\s)(\d+\.\d+\.\d+(?:-[\w.-]+)?)(?:$|\s)/)?.[1];
  if (!version) throw new Error('native_version_unavailable');
  const endpoint = location.origin + '/api/biz/v1/organization/'
    + encodeURIComponent(location.organizationId) + '/projects/' + encodeURIComponent(location.projectId)
    + '/api_keys/' + encodeURIComponent(location.apiKeyId) + '/access_tokens';
  const response = await fetch(endpoint, {
    method: 'POST', headers: { Authorization: `Bearer ${login}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ clientType: 'zcode', clientVersion: version }),
    signal: AbortSignal.timeout(30000), redirect: 'error',
  });
  if (!response.ok) throw new Error(`project_token_http_${response.status}`);
  const result = await response.json();
  const token = result?.data;
  const enabled = token?.enable ?? true;
  if (enabled === false) return '';
  if (![0, '0', 200, '200'].includes(result?.code) || enabled !== true || token.tokenType !== 'Bearer'
      || typeof token.accessToken !== 'string' || !token.accessToken.trim()
      || !Number.isFinite(token.expiresIn) || token.expiresIn <= 0
      || !Number.isFinite(token.expiresAt) || token.expiresAt * 1000 <= Date.now()) {
    throw new Error('project_token_invalid_response');
  }
  return token.accessToken.trim();
}

let store;
try {
  store = JSON.parse(fs.readFileSync(storeFile, 'utf8'));
} catch {
  process.exit(3);
}

async function main() {
  let identity = decrypt(store[`account-provider:${providerId}:identity`] || '').trim();
  if (!identity && accountType) {
    // A desktop OAuth login keeps no identity entry; its current account is
    // the active family plus that family's user_info id.
    const family = decrypt(store[OAUTH_ACTIVE_PROVIDER_KEY] || '').trim();
    if (family === accountType) {
      const userInfo = decrypt(store[oauthUserInfoKey(accountType)] || '').trim();
      if (userInfo) {
        const id = JSON.parse(userInfo).id;
        if (id != null) identity = String(id).trim();
      }
    }
  }
  if (!identity) { process.exitCode = 3; return; }
  const wanted = ACCOUNT_KEY_PREFIX + providerId + IDENTITY_SEPARATOR
    + encodeURIComponent(identity) + ACCOUNT_KEY_SUFFIX;
  const plain = decrypt(store[wanted] || '').trim() || await projectCredential(identity);
  if (!plain) { process.exitCode = 3; return; }
  process.stdout.write(plain);
}
try {
  await main();
} catch (error) {
  const code = error?.cause?.code || (error.message.startsWith("project_token_") ? error.message : "credential_resolution_failed");
  process.stderr.write(`credential for ${providerId} could not be resolved: ${code}\n`);
  process.exitCode = 4;
}
