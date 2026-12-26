package harness

// ZCode's login declaration. The official login goes to a store of the plugin's
// own, for an account whose login in the user's ZCode the system protects.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var zcodeLogin = nativeLogin{signedIn: zcodeSignedIn, commands: zcodeLoginCommands}

const zcodeCredentialSecretEnv = "ZCODE_CREDENTIAL_SECRET"

// zcodeLoginPlan is the plan kind the official login command signs in to.
const zcodeLoginPlan = "individual-coding-plan"

// zcodeLoginAccount is one account provider and the request that needs it.
type zcodeLoginAccount struct {
	zcodeRequest
	provider, family, mode string
}

// zcodeNeededAccount is the account a request needs a login for: the requested
// provider's, or without a request the plan selected in the user's ZCode. It is
// nil for a personal provider. It is also nil for a launch without a pinned
// catalogue, such as the standalone zcode: only the catalogue tells which
// providers are accounts, so there the user signs in with zcode login.
func zcodeNeededAccount(request map[string]any, directory string) (*zcodeLoginAccount, error) {
	req, err := zcodeParseRequest(request, directory)
	if err != nil {
		return nil, err
	}
	catalogue := zcodePinnedCatalogue(req.binding)
	if catalogue == "" {
		return nil, nil
	}
	rules, err := zcodeCatalogueAccountRules(catalogue)
	if err != nil {
		return nil, err
	}
	provider := nativeSelectionString(jsondoc.Get(req.wanted, "providerId"))
	if provider == "" {
		data := zcodeLaunchEnvironment(req.binding)["ZCODE_DATA_BASE_DIR"]
		if provider, err = zcodeHostSelectedAccountProvider(rules, slices.Collect(maps.Keys(rules)), data); err != nil {
			return nil, err
		}
	}
	access, declared := rules[provider]
	mode := jsondoc.Text(jsondoc.Get(access, zcodeAccessModeKey))
	if !declared || req.wanted == nil && mode != zcodeLoginPlan {
		return nil, nil
	}
	return &zcodeLoginAccount{req, provider, nativeSelectionString(jsondoc.Get(access, zcodeAccessFamilyKey)), mode}, nil
}

func zcodeSignedIn(request map[string]any, directory string) (bool, error) {
	account, err := zcodeNeededAccount(request, directory)
	if err != nil || account == nil {
		return err == nil, err
	}
	launch, environment := jsondoc.Get(account.binding, "launch"), zcodeLaunchEnvironment(account.binding)
	client := &zcodeClient{executable: jsondoc.Text(jsondoc.Get(launch, "executable")), script: nativeSelectionString(jsondoc.Get(launch, "script")),
		environment: environment, hostData: environment["ZCODE_DATA_BASE_DIR"], directory: directory}
	secret, err := client.requestAuth(account.provider, account.family, account.mode)
	// A failed token request says nothing against the login it was made with.
	if errors.Is(err, errZcodeCredentialUnavailable) {
		return true, nil
	}
	return secret != "", err
}

func zcodeLoginCommands(request map[string]any, directory string) ([]nativeLoginCommand, error) {
	account, err := zcodeNeededAccount(request, directory)
	if err != nil {
		return nil, err
	}
	if account.mode != zcodeLoginPlan {
		return nil, errors.New("官方登录命令只能登录个人编码套餐，请在 ZCode 里改选")
	}
	store, err := zcodeOwnLoginStore()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.data(), 0o700); err != nil {
		return nil, err
	}
	secret, err := store.secret()
	if err != nil {
		return nil, err
	}
	environment := zcodeLaunchEnvironment(account.binding)
	environment["ZCODE_DATA_BASE_DIR"], environment[zcodeCredentialSecretEnv] = store.data(), secret
	// The login also saves its default model, which must not become the user's.
	environment[zcodePersonalConfigEnv] = store.native(zcodePersonalConfig)
	launch := jsondoc.Object(jsondoc.Get(account.binding, "launch"))
	return []nativeLoginCommand{
		// On Windows the command itself opens its page's address cut at the first "&".
		{argv: nativeArgv(launch, "login", account.family, "--no-browser"), directory: store.data(), environment: environment,
			printsPage: true, failure: "授权没有完成，已取消或失败"},
		// The first conversation proves the plan usable, and in it the host stores the
		// project a request credential is issued for, which the login does not.
		{argv: nativeArgv(launch, "--mode", "plan", "--prompt", "只回复 OK"), directory: store.data(), environment: environment,
			failure: "已授权，但试用一次对话没有成功，请确认这个账号的套餐可用"},
	}, nil
}

// zcodeLoginStore is the plugin's own ZCode login directory.
type zcodeLoginStore string

func zcodeOwnLoginStore() (zcodeLoginStore, error) {
	directory, err := nativeLoginDirectory(host.ZCode)
	return zcodeLoginStore(directory), err
}

func (s zcodeLoginStore) data() string { return filepath.Join(string(s), "data") }

func (s zcodeLoginStore) native(name string) string {
	return filepath.Join(s.data(), ".zcode", "v2", name)
}

// secret returns the key that seals this store's login, creating it once.
func (s zcodeLoginStore) secret() (string, error) {
	path := filepath.Join(string(s), "secret")
	body, err := os.ReadFile(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return string(body), err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	secret := hex.EncodeToString(key)
	return secret, atomicfile.Publish(path, []byte(secret), 0o600, false)
}

// loginEnvironments names the login stores in the order they serve a request:
// the user's own, then the plugin's.
func (z *zcodeClient) loginEnvironments() ([]map[string]string, error) {
	var environments []map[string]string
	if nativeRegularFile(z.environment[zcodeCredentialHelperEnv]) {
		environments = append(environments, z.environment)
	}
	store, err := zcodeOwnLoginStore()
	if err != nil || !nativeRegularFile(store.native(zcodeCredentialsFile)) {
		return environments, err
	}
	environment := maps.Clone(z.environment)
	environment[zcodeCredentialHelperEnv] = store.native(zcodeCredentialsFile)
	environment[zcodeCredentialSecretEnv], err = store.secret()
	return append(environments, environment), err
}
