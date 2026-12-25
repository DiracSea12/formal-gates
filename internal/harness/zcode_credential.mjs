// Read one account provider's request credential out of one ZCode login store:
// the user's own, or the one the plugin's login command wrote.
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
// reads the account material whose key a launcher holds, through the host's cipher:
//
//     key = sha256(ZCODE_CREDENTIAL_SECRET
//                  || "zcode-credential-fallback:<platform>:<homedir>:<user>")
//     aes-256-gcm over "<iv b64url>.<tag b64url>.<ct b64url>", text forms
//     "enc:v1:<sealed>" and "enc:v2:env:<key id>:<sealed>"
//
// Every other v2 form is protected by the system for its owner and is never
// decrypted here. A value the host stored in the clear is returned as it is.
//
// The current account comes from the provider identity or active desktop OAuth
// family and user-info ID. Supported credentials are retained account-provider
// API keys and native project access tokens resolved from that account's saved
// project-key location. A desktop login serves the plan its settings select; a
// command-line login serves the one plan it was made for. Project tokens are
// obtained from the native endpoint with the existing login; this helper never
// writes the credential store.
//
// stdout contains a JSON object with secret and expiresAt. Exit 3 means the store
// holds no usable login for this provider; exit 4 means the lookup itself failed.
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import { execFileSync } from 'node:child_process';

const SEALED_V1 = 'enc:v1:';
const SEALED_V2_ENVIRONMENT = 'enc:v2:env:';
const PROJECT_LOCATION = /^project-key-location:v[12]:/;
const [ACCOUNT_KEY_PREFIX, IDENTITY_SEPARATOR, ACCOUNT_KEY_SUFFIX,
  IDENTITY_PREFIX, IDENTITY_SUFFIX, settingFile] = JSON.parse(process.argv[7]);
const OAUTH_ACTIVE_PROVIDER_KEY = 'oauth:active_provider';
const oauthUserInfoKey = (family) => `oauth:${family}:user_info`;
const authSourceKey = (provider) => `account-provider:${provider}:auth-source`;

// NoLogin means the store holds no login this program can use.
class NoLogin extends Error {}

const providerId = (process.argv[2] || '').trim();
if (!providerId) {
  process.stderr.write('usage: zcode_credential.mjs <providerId> <storeFile> <accountType> <script> <mode> <formatJSON>\n');
  process.exit(2);
}
const accountType = (process.argv[4] || '').trim();
const storeFile = process.argv[3];
if (!storeFile) {
  process.exit(2);
}

function credentialSecret() {
  const configured = (process.env.ZCODE_CREDENTIAL_SECRET || '').trim();
  if (configured) {
    return configured;
  }
  let user = 'unknown';
  try {
    user = os.userInfo().username;
  } catch {
    /* the host falls back too */
  }
  return ['zcode-credential-fallback', os.platform(), os.homedir(), user].join(':');
}

function decrypt(value) {
  let sealed;
  if (value.startsWith(SEALED_V1)) {
    sealed = value.slice(SEALED_V1.length);
  } else if (value.startsWith(SEALED_V2_ENVIRONMENT)) {
    sealed = value.slice(SEALED_V2_ENVIRONMENT.length).split(':')[1] ?? '';
  } else if (value.startsWith('enc:v2:')) {
    throw new NoLogin('system_protected');
  } else {
    return value;
  }
  const [iv, tag, ciphertext] = sealed.split('.').map(part => Buffer.from(part, 'base64url'));
  const key = crypto.createHash('sha256').update(credentialSecret()).digest();
  try {
    const decipher = crypto.createDecipheriv('aes-256-gcm', key, iv);
    decipher.setAuthTag(tag);
    return Buffer.concat([decipher.update(ciphertext), decipher.final()]).toString('utf8');
  } catch {
    throw new NoLogin('sealed_with_another_key');
  }
}

// A desktop login serves only its signed-in account's selected plan.
function desktopPlanSelected(family, identity, mode) {
  const user = JSON.parse(decrypt(store[oauthUserInfoKey(family)] || '{}'));
  if (String(user.id ?? '') !== identity || !fs.existsSync(settingFile)) {
    return false;
  }
  const setting = JSON.parse(fs.readFileSync(settingFile, 'utf8'));
  return setting.providerFamilyDomain === family
    && setting.providerFamilyConnectionSelections?.[family]?.kind === mode;
}

let expiresAt = 0;
async function projectCredential(identity) {
  const script = process.argv[5] || '';
  const mode = process.argv[6] || '';
  if (!script || !mode) {
    return '';
  }
  const family = decrypt(store[OAUTH_ACTIVE_PROVIDER_KEY] || '').trim();
  if (family !== accountType) {
    return '';
  }
  const commandLineLogin = decrypt(store[authSourceKey(providerId)] || '') === 'oauth';
  if (!commandLineLogin && !desktopPlanSelected(family, identity, mode)) {
    return '';
  }
  const personalSelection = commandLineLogin ? 'default' : 'non-team';
  const login = decrypt(store[`oauth:${family}:access_token`] || '').trim().replace(/^Bearer\s+/i, '');
  if (!login) {
    return '';
  }
  const locations = [];
  for (const [key, value] of Object.entries(store)) {
    if (!PROJECT_LOCATION.test(key)) {
      continue;
    }
    const scope = JSON.parse(decodeURIComponent(key.replace(PROJECT_LOCATION, '')));
    if (!Array.isArray(scope) || scope.length !== 6 || scope[1] !== family
        || String(scope[2]) !== identity || scope[4] !== 1) {
      continue;
    }
    const team = scope[3];
    if (mode === 'team-coding-plan' ? !team : team != null) {
      continue;
    }
    if (mode !== 'team-coding-plan' && scope[5] !== personalSelection) {
      continue;
    }
    const origin = new URL(scope[0]).origin;
    const location = JSON.parse(decrypt(value));
    if (![location.organizationId, location.projectId, location.apiKeyId]
      .every(value => typeof value === 'string' && value.trim())) {
      continue;
    }
    if (team && (location.organizationId !== team.organizationId || location.projectId !== team.projectId)) {
      continue;
    }
    locations.push({ origin, ...location });
  }
  // Several project scopes must never select an arbitrary account or project.
  if (locations.length !== 1) {
    return '';
  }
  const location = locations[0];
  const versionText = execFileSync(process.execPath, [script, '--version'], {
    encoding: 'utf8', timeout: 15000, stdio: ['ignore', 'pipe', 'ignore'], windowsHide: true,
  }).trim();
  const version = versionText.match(/(?:^|\s)(\d+\.\d+\.\d+(?:-[\w.-]+)?)(?:$|\s)/)?.[1];
  if (!version) {
    throw new Error('native_version_unavailable');
  }
  const endpoint = location.origin + '/api/biz/v1/organization/'
    + encodeURIComponent(location.organizationId) + '/projects/' + encodeURIComponent(location.projectId)
    + '/api_keys/' + encodeURIComponent(location.apiKeyId) + '/access_tokens';
  const response = await fetch(endpoint, {
    method: 'POST', headers: { Authorization: `Bearer ${login}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ clientType: 'zcode', clientVersion: version }),
    signal: AbortSignal.timeout(30000), redirect: 'error',
  });
  if (response.status === 401) {
    throw new NoLogin('login_expired');
  }
  if (!response.ok) {
    throw new Error(`project_token_http_${response.status}`);
  }
  const result = await response.json();
  const token = result?.data;
  const enabled = token?.enable ?? true;
  if (enabled === false) {
    return '';
  }
  if (![0, '0', 200, '200'].includes(result?.code) || enabled !== true || token.tokenType !== 'Bearer'
      || typeof token.accessToken !== 'string' || !token.accessToken.trim()
      || !Number.isFinite(token.expiresIn) || token.expiresIn <= 0
      || !Number.isFinite(token.expiresAt) || token.expiresAt * 1000 <= Date.now()) {
    throw new Error('project_token_invalid_response');
  }
  expiresAt = token.expiresAt;
  return token.accessToken.trim();
}

let store;
try {
  store = JSON.parse(fs.readFileSync(storeFile, 'utf8'));
} catch {
  process.exit(3);
}

async function main() {
  let identity = decrypt(store[IDENTITY_PREFIX + providerId + IDENTITY_SUFFIX] || '').trim();
  if (!identity && accountType) {
    // A desktop OAuth login keeps no identity entry; its current account is
    // the active family plus that family's user_info id.
    const family = decrypt(store[OAUTH_ACTIVE_PROVIDER_KEY] || '').trim();
    if (family === accountType) {
      const userInfo = decrypt(store[oauthUserInfoKey(accountType)] || '').trim();
      if (userInfo) {
        const id = JSON.parse(userInfo).id;
        if (id != null) {
          identity = String(id).trim();
        }
      }
    }
  }
  if (!identity) {
    process.exitCode = 3;
    return;
  }
  const wanted = ACCOUNT_KEY_PREFIX + providerId + IDENTITY_SEPARATOR
    + encodeURIComponent(identity) + ACCOUNT_KEY_SUFFIX;
  const plain = decrypt(store[wanted] || '').trim() || await projectCredential(identity);
  if (!plain) {
    process.exitCode = 3;
    return;
  }
  process.stdout.write(JSON.stringify({ secret: plain, expiresAt }));
}
try {
  await main();
} catch (error) {
  const noLogin = error instanceof NoLogin;
  const code = error?.cause?.code || (noLogin || error.message.startsWith("project_token_") ? error.message : "credential_resolution_failed");
  process.stderr.write(`credential for ${providerId} could not be resolved: ${code}\n`);
  process.exitCode = noLogin ? 3 : 4;
}
