package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Security-log access is required; run this probe outside the Windows sandbox.
func TestPanelBrowserDoesNotAttemptWindowsLogon(t *testing.T) {
	if os.Getenv("FORMAL_GATES_BROWSER_LOGON_AUDIT") != "1" {
		t.Skip("set FORMAL_GATES_BROWSER_LOGON_AUDIT=1 with Security-log access")
	}
	query := func(script string, result any) {
		t.Helper()
		out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; "+script).CombinedOutput()
		if err != nil {
			t.Fatalf("Security-log verification unavailable: %v %s", err, out)
		}
		if err := json.Unmarshal(out, result); err != nil {
			t.Fatalf("Security-log response: %v %s", err, out)
		}
	}
	var start int64
	query("(Get-WinEvent -LogName Security -MaxEvents 1).RecordId | ConvertTo-Json", &start)
	browser := panelBrowser(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><pre id="domresult">RESULT
PASS local page
END</pre></body></html>`)
	}))
	defer server.Close()
	profile := os.Getenv("FORMAL_GATES_DOM_PROFILE")
	marker := filepath.Join(profile, "audit-profile-marker")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(marker)
	for n := 0; n < 2; n++ {
		domResults(t, runDOM(t, browser, server.URL))
		domResults(t, cdpDOM(t, browser, server.URL, 800, 600))
		if body, err := os.ReadFile(marker); err != nil || string(body) != "retained" || os.Getenv("FORMAL_GATES_DOM_PROFILE") != profile {
			t.Fatalf("browser launch replaced its profile: %q %v", body, err)
		}
	}
	time.Sleep(2 * time.Second)
	var failures []int64
	query(fmt.Sprintf(`$events = @(Get-WinEvent -LogName Security -FilterXPath '*[System[(EventID=4625) and (EventRecordID>%d)]]' -ErrorAction SilentlyContinue); $ids = @($events | Where-Object { $xml=[xml]$_.ToXml(); @($xml.Event.EventData.Data | Where-Object { $_.Name -eq 'ProcessName' -and $_.'#text' -match '(?i)(chrome|msedge|chromium).exe$' }).Count -gt 0 } | ForEach-Object { $_.RecordId }); ConvertTo-Json -InputObject $ids`, start), &failures)
	if len(failures) != 0 {
		t.Fatalf("browser produced failed Windows logons: Security record IDs %v", failures)
	}
	t.Logf("four browser launches reused %s; no browser-attributed event 4625 after record %d", profile, start)
}
