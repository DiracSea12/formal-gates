package panel

import (
	"fmt"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/settings"
)

func TestPanelDOMFooterSaveAndSelection(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, browserSlots) {
		return
	}
	browser := panelBrowser(t)
	for _, viewport := range []struct {
		width, height, scale int
		edge                 string
	}{
		{1440, 900, 1, "right"},
		{800, 540, 2, "left"},
		{800, 500, 1, "right"},
		{800, 500, 2, "left"},
	} {
		t.Run(fmt.Sprintf("%dx%d-scale%d", viewport.width, viewport.height, viewport.scale), func(t *testing.T) {
			home, root := panelHome(t), t.TempDir()
			candidate := intakeFixture(t, root)
			selectionConfig(t, root, home, "面板")
			if _, err := settings.UseConfiguration(root, home, "project", "面板", nil); err != nil {
				t.Fatal(err)
			}
			server, _ := startDomServer(t, Backend{Application: testDependencies(), Root: root, Home: home}, nil)
			window, err := server.NewWindow(root, candidate, "", "")
			if err != nil {
				t.Fatal(err)
			}
			keepDomWindowAlive(t, server, window.ID)
			url := window.URL + fmt.Sprintf("&probe=footer&scale=%d&edge=%s", viewport.scale, viewport.edge)
			domResults(t, cdpDOM(t, browser, url, viewport.width, viewport.height))
			state, err := (Backend{Application: testDependencies(), Root: root, Home: home}).State()
			if err != nil {
				t.Fatal(err)
			}
			saved := false
			for _, option := range state.Configurations {
				if option.Name == "面板" {
					saved = option.Configuration.RoundLimits["product-review"] == 4
				}
			}
			if !saved {
				t.Fatal("footer save did not persist the changed round limit")
			}
			if result := window.Result(); result.Status != "selected" || result.Configuration != "面板" {
				t.Fatalf("footer selection did not commit the saved configuration: %+v", result)
			}
			if _, err := app.CheckIntakeSelection(root, candidate, "面板", ""); err != nil {
				t.Fatal("saved selection is invalid:", err)
			}
		})
	}
}
