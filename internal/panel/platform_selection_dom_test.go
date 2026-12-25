package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

type waitingCataloguePlatform struct {
	countedPanelPlatform
	release <-chan struct{}
	reason  string
}

func (p *waitingCataloguePlatform) SelectionOptionsContext(ctx context.Context, root, launcher, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	if p.release != nil {
		select {
		case <-p.release:
		case <-ctx.Done():
			return host.SelectionCatalogue{}, ctx.Err()
		}
	}
	if p.reason != "" {
		return host.SelectionCatalogue{}, errors.New(p.reason)
	}
	catalogue, err := p.countedPanelPlatform.SelectionOptionsContext(ctx, root, launcher, target, native, model)
	id := p.descriptor.ID
	catalogue.Models[0].Family = id
	catalogue.Models[0].ContextTokens = 123456
	catalogue.Models[0].Efforts = []string{id + "-high"}
	catalogue.Current.Effort = id + "-high"
	catalogue.Default = catalogue.Current
	catalogue.Options = []host.SelectionOption{{ID: id + "_option", Kind: "text", Current: id + " native option"}}
	return catalogue, err
}

func TestPanelDOMPlatformChangeClearsPreviousCatalogueWhileWaiting(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	for _, outcome := range []string{"success", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			browser, home, root := panelBrowser(t), panelHome(t), t.TempDir()
			release := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			id := "panelplatformchange" + outcome
			initial := &waitingCataloguePlatform{countedPanelPlatform: countedPanelPlatform{descriptor: host.Descriptor{ID: id + "initial", InstallName: id + "initial", Installable: true}}}
			next := &waitingCataloguePlatform{countedPanelPlatform: countedPanelPlatform{descriptor: host.Descriptor{ID: id + "next", InstallName: id + "next", Installable: true}}, release: release}
			if outcome == "failure" {
				next.reason = next.descriptor.ID + " account expired"
			}
			for _, platform := range []*waitingCataloguePlatform{initial, next} {
				if err := host.Register(platform); err != nil {
					t.Fatal(err)
				}
			}
			installPanelCursorHost(t, home, root, "cursor-cli")
			configuration := settings.DefaultConfiguration()
			configuration.Execution = map[string]settings.ExecutionChoice{"repair": {Provider: initial.descriptor.ID}}
			if _, err := settings.WriteConfiguration(root, home, "project", "Platform choices", configuration, false, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(root, home, "project", "Platform choices", nil); err != nil {
				t.Fatal(err)
			}
			log := &tupleLog{}
			middleware := func(handler http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/__release_platform_catalogue" {
						once.Do(func() { close(release) })
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if r.URL.Path == "/api/execution-options" {
						q := r.URL.Query()
						log.add(q.Get("node") + "|" + q.Get("platform") + "|" + q.Get("model") + "|" + q.Get("effort") + "|" + q.Get("runId"))
					}
					handler.ServeHTTP(w, r)
				})
			}
			probe := "const platformCatalogueOutcome = " + strconv.Quote(outcome) + ";\n" + platformCatalogueSwitchProbe
			server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil, middleware, domProbeMiddleware(t, probe))
			window, err := server.NewWindow(root, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			domResults(t, cdpDOM(t, browser, window.URL, 1440, 900))
			want := []string{"development|" + initial.descriptor.ID + "|||", "development|" + next.descriptor.ID + "|||"}
			got := log.all()
			if len(got) != len(want) {
				t.Fatalf("catalogue requests = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("catalogue request = %q, want %q", got[i], want[i])
				}
			}
		})
	}
}

const platformCatalogueSwitchProbe = `
(async () => {
	const results = [], q = s => document.querySelector(s), ok = (name, value) => results.push((value ? "PASS " : "FAIL ") + name);
	const wait = async fn => {
		for (let i = 0; i < 300; i++) {
			if (fn()) return;
			await new Promise(resolve => setTimeout(resolve, 20));
		}
		throw Error("platform catalogue did not reach the expected state");
	};
	const initial = "panelplatformchange" + platformCatalogueOutcome + "initial", next = "panelplatformchange" + platformCatalogueOutcome + "next";
	const provider = () => q('#insp select[data-f="provider"]');
	const choose = value => { provider().value = value; provider().dispatchEvent(new Event("change", { bubbles: true })); };
	const oldDetailsAbsent = () => !q('#insp [data-exec="model"]') && !q('#insp [data-exec="variant"]') && !q('#insp [data-exec="effort"]') && !q('#insp [data-exec="option"]') && !q('#insp').textContent.includes("原生模型上限");
	try {
		await wait(() => q('.node[data-resp="repair"]'));
		closeDrawer();
		q('.node[data-resp="repair"]').click();
		await wait(() => q('#insp select[data-f="variant"]'));
		ok("initial platform reports its model efforts options and limits", q('#insp select[data-f="model"]').options[0].textContent.includes(initial + "-model") && q('#insp button[data-e="' + initial + '-high"]') && q('#insp [data-f="option:' + initial + '_option"]') && q('#insp').textContent.includes("原生模型上限"));
		const control = provider(), round = q('#insp [data-f="round"]');
		control.focus();
		choose(next);
		ok("platform commit immediately removes all previous platform details", oldDetailsAbsent());
		ok("waiting shows account guidance and keeps the platform control focused", q('#insp .load')?.textContent.includes("账号登录与套餐状态") && provider() === control && document.activeElement === control && !control.disabled && q('#insp [data-f="round"]') === round);
		await poll();
		ok("polling cannot restore the previous platform details", oldDetailsAbsent() && provider() === control);
		choose(initial);
		ok("returning to the cached platform displays only its own model", q('#insp select[data-f="model"]')?.options[0].textContent.includes(initial + "-model"));
		choose(next);
		ok("returning to the pending platform clears the cached platform again", oldDetailsAbsent());
		await fetch('/__release_platform_catalogue');
		if (platformCatalogueOutcome === "failure") {
			await wait(() => q('#insp input[data-f="exec:model"]'));
			ok("failure reports the selected platform reason without restoring old choices", q('#insp').textContent.includes(next + " account expired") && q('#insp input[data-f="exec:model"]').value === "" && !q('#insp [data-exec="variant"]') && !q('#insp [data-exec="option"]'));
		} else {
			await wait(() => q('#insp [data-f="option:' + next + '_option"]'));
			ok("successful reply contains only the selected platform model efforts and options", q('#insp select[data-f="model"]').options[0].textContent.includes(next + "-model") && q('#insp button[data-e="' + next + '-high"]') && !q('#insp [data-f="option:' + initial + '_option"]'));
			ok("platform focus survives its successful reply", provider() === control && document.activeElement === control);
		}
		ok("switching leaves model effort and native options inherited", execOf(work, sel).provider === next && !execOf(work, sel).model && !execOf(work, sel).reasoningEffort && Object.keys(execOf(work, sel).options).length === 0);
	} catch (error) {
		ok(error.stack, false);
		await fetch('/__release_platform_catalogue');
	}
	const out = document.createElement('pre');
	out.id = 'domresult';
	out.textContent = "RESULT\n" + results.join("\n") + "\nEND";
	document.body.append(out);
})();
`

func TestPanelDOMPlatformCatalogueRequestOwnership(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	for _, scenario := range []struct {
		name, initial, pending string
		same, lateFailure      bool
	}{
		{name: "inheritedexplicit", pending: "host", same: true},
		{name: "explicitinherited", initial: "host", same: true},
		{name: "otherinherited", initial: "other"},
		{name: "latefailure", pending: "other", lateFailure: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			browser, home, root := panelBrowser(t), panelHome(t), t.TempDir()
			other := "panelrequest" + scenario.name + "other"
			providers := map[string]string{"": "", "host": host.Cursor, "other": other}
			platform := &waitingCataloguePlatform{countedPanelPlatform: countedPanelPlatform{descriptor: host.Descriptor{ID: other, InstallName: other, Installable: true}}}
			if err := host.Register(platform); err != nil {
				t.Fatal(err)
			}
			const hostModel = "inheritedhost"
			installPanelCursorHost(t, home, root, "cursor-model-"+hostModel)
			configuration := settings.DefaultConfiguration()
			configuration.Execution = map[string]settings.ExecutionChoice{"repair": {Provider: providers[scenario.initial]}}
			if _, err := settings.WriteConfiguration(root, home, "project", "Request choices", configuration, false, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.UseConfiguration(root, home, "project", "Request choices", nil); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			log := &tupleLog{}
			middleware := func(handler http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/__release_platform_request" {
						once.Do(func() { close(release) })
						w.WriteHeader(http.StatusNoContent)
						return
					}
					if r.URL.Path == "/api/execution-options" {
						q := r.URL.Query()
						log.add(r.Method + "|" + q.Get("node") + "|" + q.Get("platform") + "|" + q.Get("model") + "|" + q.Get("effort") + "|" + q.Get("runId"))
						if q.Get("platform") == providers[scenario.pending] {
							select {
							case <-release:
							case <-r.Context().Done():
								return
							}
							if scenario.lateFailure {
								http.Error(w, `{"error":"previous platform account expired"}`, http.StatusServiceUnavailable)
								return
							}
						}
					}
					handler.ServeHTTP(w, r)
				})
			}
			parameters, err := json.Marshal(map[string]any{
				"host": providers["host"], "hostModel": hostModel, "initial": providers[scenario.initial], "pending": providers[scenario.pending],
				"same": scenario.same, "lateFailure": scenario.lateFailure,
			})
			if err != nil {
				t.Fatal(err)
			}
			probe := "const platformRequestScenario = " + string(parameters) + ";\n" + platformCatalogueOwnershipProbe
			server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil, middleware, domProbeMiddleware(t, probe))
			window, err := server.NewWindow(root, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			domResults(t, cdpDOM(t, browser, window.URL, 1440, 900))
			want := []string{"GET|development|" + providers[scenario.initial] + "|||", "GET|development|" + providers[scenario.pending] + "|||"}
			if scenario.lateFailure {
				want = append(want, "GET|development|"+providers["host"]+"|||")
			}
			got := log.all()
			if len(got) != len(want) {
				t.Fatalf("catalogue requests = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("catalogue request = %q, want %q", got[i], want[i])
				}
			}
		})
	}
}

const platformCatalogueOwnershipProbe = `
(async () => {
	const results = [], q = s => document.querySelector(s), ok = (name, value) => results.push((value ? "PASS " : "FAIL ") + name);
	const wait = async fn => {
		for (let i = 0; i < 300; i++) {
			if (fn()) return;
			await new Promise(resolve => setTimeout(resolve, 20));
		}
		throw Error("platform request did not reach the expected state");
	};
	const scenario = platformRequestScenario;
	const provider = () => q('#insp select[data-f="provider"]');
	const choose = value => { provider().value = value; provider().dispatchEvent(new Event("change", { bubbles: true })); };
	const oldDetailsAbsent = () => !q('#insp [data-exec="model"]') && !q('#insp [data-exec="variant"]') && !q('#insp [data-exec="effort"]') && !q('#insp [data-exec="option"]') && !q('#insp').textContent.includes("原生模型上限");
	// Cursor reports its models and its two native switches, and no effort levels.
	const hostCatalogueShown = () => q('#insp select[data-f="model"]').options[0].textContent.includes(scenario.hostModel) && q('#insp .efforts').textContent.includes("该平台未报告强度档") && q('#insp [data-f="option:trust"]') && q('#insp [data-f="option:force"]');
	try {
		await wait(() => q('.node[data-resp="repair"]'));
		closeDrawer();
		q('.node[data-resp="repair"]').click();
		await wait(() => q('#insp select[data-f="model"]') && !q('#insp [data-f="refresh-options"]').disabled);
		ok("initial provider matches the saved choice", provider().value === scenario.initial);
		const control = provider(), model = q('#insp select[data-f="model"]');
		control.focus();
		choose(scenario.pending);
		const pendingKey = sigOptKey();
		const waitingCorrectly = () => scenario.same
			? q('#insp select[data-f="model"]') === model && q('#insp .efforts .hint')?.textContent.includes("正在获取强度档") && !q('#insp .lockmsg.load') && !q('#insp .efforts button')
			: oldDetailsAbsent() && q('#insp .load')?.textContent.includes("正在获取平台/模型选项");
		ok("pending catalogue retains models only for the same resolved platform", waitingCorrectly());
		await poll();
		await renderInspector();
		ok("repeated rendering preserves the pending platform state and focus", waitingCorrectly() && provider() === control && document.activeElement === control && !control.disabled);
		if (scenario.lateFailure) {
			choose(scenario.host);
			await wait(() => platformOptions()?.platform === scenario.host && !q('#insp [data-f="refresh-options"]').disabled);
			const currentModel = q('#insp select[data-f="model"]'), generation = inspGen, currentOptions = platformOptions();
			await fetch('/__release_platform_request');
			await wait(() => optCache[pendingKey]?.error);
			await poll();
			ok("late failure is cached only for the previous platform", optCache[pendingKey].error.includes("previous platform account expired") && platformOptions() === currentOptions);
			ok("late failure cannot rebuild or replace the current form", inspGen === generation && provider() === control && q('#insp select[data-f="model"]') === currentModel && control.value === scenario.host && !q('#insp').textContent.includes("previous platform account expired"));
			ok("current platform retains its own complete catalogue", hostCatalogueShown());
		} else {
			await fetch('/__release_platform_request');
			await wait(() => platformOptions()?.platform === scenario.host && !q('#insp [data-f="refresh-options"]').disabled);
			ok("resolved inherited platform supplies its own complete catalogue", hostCatalogueShown());
			ok("same platform reply retains the mounted model selector", !scenario.same || q('#insp select[data-f="model"]') === model);
		}
	} catch (error) {
		ok(error.stack, false);
		await fetch('/__release_platform_request');
	}
	const out = document.createElement('pre');
	out.id = 'domresult';
	out.textContent = "RESULT\n" + results.join("\n") + "\nEND";
	document.body.append(out);
})();
`
