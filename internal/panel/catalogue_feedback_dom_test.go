package panel

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

type unavailableCataloguePlatform struct {
	countedPanelPlatform
	release <-chan struct{}
	reason  string
}

func (p *unavailableCataloguePlatform) SelectionOptionsContext(ctx context.Context, root, launcher, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	<-p.release
	return host.SelectionCatalogue{}, errors.New(p.reason)
}

func TestPanelDOMCatalogueFeedbackWhileWaitingAndAfterFailure(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	platform := &unavailableCataloguePlatform{
		countedPanelPlatform: countedPanelPlatform{descriptor: host.Descriptor{ID: "panelfeedback", InstallName: "panelfeedback", Installable: true}},
		release:              release,
		reason:               "native account expired\nsubscription unavailable <b>original</b>",
	}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	home, root := panelHome(t), t.TempDir()
	installPanelCursorHost(t, home, root, "cursor-cli")
	configuration := settings.DefaultConfiguration()
	configuration.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: platform.descriptor.ID}}
	if _, err := settings.WriteConfiguration(root, home, "project", "Feedback", configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "Feedback", nil); err != nil {
		t.Fatal(err)
	}
	middleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/__release_catalogue" {
				once.Do(func() { close(release) })
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil, middleware, domProbeMiddleware(t, catalogueFeedbackProbe))
	window, err := server.NewWindow(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	keepDomWindowAlive(t, server, window.ID)
	dump := cdpDOM(t, browser, window.URL, 1440, 900)
	domResults(t, dump)
}

const catalogueFeedbackProbe = `
(async()=>{
 const results=[],q=s=>document.querySelector(s),ok=(name,value)=>results.push((value?"PASS ":"FAIL ")+name);
 const wait=async fn=>{for(let i=0;i<300;i++){if(fn())return;await new Promise(r=>setTimeout(r,20));}throw Error("catalogue feedback did not appear");};
 const reason="native account expired\nsubscription unavailable <b>original</b>";
 try{
  await wait(()=>q('.node[data-resp="product-review"]'));closeDrawer();q('.node[data-resp="product-review"]').click();
  await wait(()=>q('#insp .load'));
  ok("directory wait shows account guidance at once",q('#insp .load').textContent.includes("正在获取平台/模型选项…如长时间无法获取，请检查该平台的账号登录与套餐状态"));
  await fetch("/__release_catalogue");
  await wait(()=>q('#insp').textContent.includes(reason));
  const original=[...q('#insp').querySelectorAll('.lockmsg div')].find(e=>e.textContent.includes(reason));
  ok("failed native query exposes its original multiline reason",!!original&&getComputedStyle(original).whiteSpace==="pre-wrap");
  ok("native reason is text rather than HTML",!original.querySelector('b'));
  q('#insp [data-f="refresh-options"]').click();
  await wait(()=>!q('#insp [data-f="refresh-options"]').disabled&&q('#insp').textContent.includes(reason));
  ok("refresh preserves the original reason",q('#insp').textContent.includes(reason));
 }catch(error){ok(error.stack,false);await fetch("/__release_catalogue");}
 const out=document.createElement("pre");out.id="domresult";out.textContent="RESULT\n"+results.join("\n")+"\nEND";document.body.appendChild(out);
})()
`
