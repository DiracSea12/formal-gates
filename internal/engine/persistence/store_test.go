package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/definition"
)

// assertStateDirExact 断言状态目录的条目集合恰好等于 want。write.lock 是
// 持久的目录互斥工件（内核文件锁永不删除），是否在档由调用方按各自场
// 景显式列出。
func assertStateDirExact(t *testing.T, dir string, want ...string) {
	t.Helper()
	names := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	expected := map[string]bool{}
	for _, name := range want {
		expected[name] = true
	}
	if !reflect.DeepEqual(names, expected) {
		t.Fatalf("state dir entries = %v, want exactly %v", names, want)
	}
}

// newTestStore 在隔离临时目录构造 Store（不触碰真实用户路径）。
func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir(), testStoreConfig())
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return store
}

// staticFingerprint 返回恒定指纹的收集函数。
func staticFingerprint(fp string) func() (string, error) {
	return func() (string, error) { return fp, nil }
}

// flipFingerprint 第一次调用返回 expected、之后返回 changed，模拟写后
// 外部事实变化。
func flipFingerprint(expected, changed string) func() (string, error) {
	first := true
	return func() (string, error) {
		if first {
			first = false
			return expected, nil
		}
		return changed, nil
	}
}

// stateBytes 读取当前 state.json 原始字节（断言“绝不写状态”用）。
func stateBytes(t *testing.T, store *Store) []byte {
	t.Helper()
	data, err := os.ReadFile(store.statePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read state: %v", err)
	}
	return data
}

// assertNothingWritten 断言被拒路径既没写状态文件也没留 intent。
func assertNothingWritten(t *testing.T, store *Store, before []byte) {
	t.Helper()
	if after := stateBytes(t, store); !reflect.DeepEqual(before, after) {
		t.Fatalf("state file changed on rejected path:\nbefore %q\nafter  %q", before, after)
	}
	if _, err := os.Stat(store.intentPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("intent record exists after rejection: %v", err)
	}
}

// writeRawDocument 直接手写一份以当前身份为基线的 state.json，mutate
// 可改写或删除字段，用于构造缺失/篡改/外来文件。
func writeRawDocument(t *testing.T, store *Store, mutate func(map[string]any)) {
	t.Helper()
	doc := map[string]any{
		"writer":                    Writer,
		"stateSchemaVersion":        expectedEnvelope(store.cfg).StateSchemaVersion,
		"workflowDefinitionVersion": definition.WorkflowDefinitionVersion,
		"definitionDigest":          definition.WorkflowDefinitionDigest,
		"packageDigest":             store.cfg.PackageDigest,
		"revision":                  1,
		"contentDigest":             "sha256:placeholder",
		"content":                   map[string]any{"phase": "INTAKE"},
	}
	if mutate != nil {
		mutate(doc)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal raw document: %v", err)
	}
	if err := os.WriteFile(store.statePath(), append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write raw document: %v", err)
	}
}

// TestSaveLoadRoundTrip：正向闭环——保存后可读取，信封字段精确、revision
// 单调推进、协议残留（intent/temp）清除干净。
func TestSaveLoadRoundTrip(t *testing.T) {
	store := newTestStore(t)
	content := map[string]any{"phase": "INTAKE", "tasks": []any{}}
	res, err := store.Save(Transaction{
		ExpectedRevision:    0,
		ExpectedFingerprint: "fp-1",
		CollectFingerprint:  staticFingerprint("fp-1"),
		Content:             content,
	})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if res.Revision != 1 {
		t.Fatalf("first save revision = %d, want 1", res.Revision)
	}
	snap, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snap.Revision != 1 {
		t.Fatalf("snapshot revision = %d, want 1", snap.Revision)
	}
	var loaded map[string]any
	if err := json.Unmarshal(snap.Content, &loaded); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	if !reflect.DeepEqual(loaded, content) {
		t.Fatalf("content round trip mismatch:\n got  %#v\n want %#v", loaded, content)
	}

	// 顺序写入：revision 每次单调 +1，内容与摘要随之更新。
	res, err = store.Save(Transaction{
		ExpectedRevision:    snap.Revision,
		ExpectedFingerprint: "fp-2",
		CollectFingerprint:  staticFingerprint("fp-2"),
		Content:             map[string]any{"phase": "DEV", "done": []string{"intake"}},
	})
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if res.Revision != 2 {
		t.Fatalf("second save revision = %d, want 2", res.Revision)
	}
	snap2, err := store.Load()
	if err != nil {
		t.Fatalf("load after second save: %v", err)
	}
	if snap2.Revision != 2 || snap2.ContentDigest == snap.ContentDigest {
		t.Fatalf("revision/digest did not advance: rev=%d digest-equal=%v", snap2.Revision, snap2.ContentDigest == snap.ContentDigest)
	}

	// 磁盘形态：五个信封字段 + revision + contentDigest 精确在档；协议
	// 残留清除干净（目录里只剩 state.json 与持久的锁文件）。
	raw, err := os.ReadFile(store.statePath())
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("decode state file: %v", err)
	}
	env := expectedEnvelope(store.cfg)
	for field, want := range map[string]any{
		"writer":                    env.Writer,
		"stateSchemaVersion":        env.StateSchemaVersion,
		"workflowDefinitionVersion": env.WorkflowDefinitionVersion,
		"definitionDigest":          env.DefinitionDigest,
		"packageDigest":             env.PackageDigest,
		"revision":                  float64(2),
		"contentDigest":             snap2.ContentDigest,
	} {
		if got := onDisk[field]; got != want {
			t.Fatalf("state file %s = %v, want %v", field, got, want)
		}
	}
	assertStateDirExact(t, store.dir, stateFileName, lockFileName)
}

// TestLoadMissingState：全新目录读取返回 fs.ErrNotExist。
func TestLoadMissingState(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.Load(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("load on empty dir err = %v, want fs.ErrNotExist", err)
	}
}

// TestNewStoreRequiresPackageDigest：没有安装身份就没有合法信封，构造
// 期直接拒绝。
func TestNewStoreRequiresPackageDigest(t *testing.T) {
	if _, err := NewStore(t.TempDir(), Config{}); err == nil {
		t.Fatal("empty PackageDigest accepted")
	}
	if _, err := NewStore(t.TempDir(), Config{PackageDigest: " "}); err == nil {
		t.Fatal("blank PackageDigest accepted")
	}
}

// TestSaveRejectsBadTransactions：事务参数缺失（内容、收集函数、期望
// 指纹）在加锁前拒绝，目录里什么都不产生。
func TestSaveRejectsBadTransactions(t *testing.T) {
	store := newTestStore(t)
	cases := []struct {
		name string
		tx   Transaction
	}{
		{"nil content", Transaction{ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp")}},
		{"nil collector", Transaction{ExpectedFingerprint: "fp", Content: map[string]any{}}},
		{"empty fingerprint", Transaction{CollectFingerprint: staticFingerprint(""), Content: map[string]any{}}},
	}
	for _, tc := range cases {
		if _, err := store.Save(tc.tx); err == nil {
			t.Fatalf("%s accepted", tc.name)
		}
		if entries, err := os.ReadDir(store.dir); err == nil && len(entries) != 0 {
			t.Fatalf("%s left files in state dir", tc.name)
		}
	}
}

// TestSaveNeverWritesOnUnsupportedEnvelope：磁盘信封缺失字段或值不精确
// 时，Load 与 Save 都以 UNSUPPORTED_RUN_VERSION 拒绝，state.json 原字节
// 保持不变（绝不写状态）。
func TestSaveNeverWritesOnUnsupportedEnvelope(t *testing.T) {
	missing := []string{
		"writer", "stateSchemaVersion", "workflowDefinitionVersion", "definitionDigest", "packageDigest",
	}
	wrong := []struct {
		name  string
		field string
		value any
	}{
		{"writer legacy", "writer", "legacy"},
		{"schema other", "stateSchemaVersion", expectedEnvelope(testStoreConfig()).StateSchemaVersion + "-other"},
		{"schema 2", "stateSchemaVersion", "2"},
		{"definition version 1", "workflowDefinitionVersion", "1"},
		{"definition digest other", "definitionDigest", "sha256:0123"},
		{"package digest stale", "packageDigest", "sha256:stale"},
	}
	for _, field := range missing {
		store := newTestStore(t)
		writeRawDocument(t, store, func(doc map[string]any) { delete(doc, field) })
		before := stateBytes(t, store)
		verifyUnsupportedAndUnwritten(t, store, before, field)
	}
	for _, tc := range wrong {
		store := newTestStore(t)
		writeRawDocument(t, store, func(doc map[string]any) { doc[tc.field] = tc.value })
		before := stateBytes(t, store)
		verifyUnsupportedAndUnwritten(t, store, before, tc.field)
	}
}

func verifyUnsupportedAndUnwritten(t *testing.T, store *Store, before []byte, field string) {
	t.Helper()
	_, loadErr := store.Load()
	if loadErr == nil {
		t.Fatalf("load accepted invalid %s", field)
	}
	var unsupported *UnsupportedRunVersionError
	if !errors.As(loadErr, &unsupported) {
		t.Fatalf("load error for %s is %T, want *UnsupportedRunVersionError", field, loadErr)
	}
	_, saveErr := store.Save(Transaction{
		ExpectedRevision:    1,
		ExpectedFingerprint: "fp",
		CollectFingerprint:  staticFingerprint("fp"),
		Content:             map[string]any{"phase": "DEV"},
	})
	if !errors.As(saveErr, &unsupported) {
		t.Fatalf("save error for %s is %v, want *UnsupportedRunVersionError", field, saveErr)
	}
	assertNothingWritten(t, store, before)
}

// TestLoadRejectsTamperedContent：内容被改动而 contentDigest 未更新时，
// 读取与写入都以完整性错误拒绝，原字节不变（篡改可检测）。
func TestLoadRejectsTamperedContent(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.Save(Transaction{
		ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"),
		Content: map[string]any{"phase": "INTAKE"},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	// 只改内容字段，保留信封与摘要——模拟手工篡改。
	raw, err := os.ReadFile(store.statePath())
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	doc["content"] = map[string]any{"phase": "SEALED", "forged": true}
	patched, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal patched: %v", err)
	}
	if err := os.WriteFile(store.statePath(), append(patched, '\n'), 0o600); err != nil {
		t.Fatalf("write patched: %v", err)
	}
	before := stateBytes(t, store)

	_, loadErr := store.Load()
	var integrity *IntegrityMismatchError
	if !errors.As(loadErr, &integrity) {
		t.Fatalf("load error is %v, want *IntegrityMismatchError", loadErr)
	}
	_, saveErr := store.Save(Transaction{
		ExpectedRevision:    1,
		ExpectedFingerprint: "fp",
		CollectFingerprint:  staticFingerprint("fp"),
		Content:             map[string]any{"phase": "DEV"},
	})
	if !errors.As(saveErr, &integrity) {
		t.Fatalf("save on tampered state error is %v, want *IntegrityMismatchError", saveErr)
	}
	assertNothingWritten(t, store, before)
}

// TestLoadReusesVerificationOnlyForIdenticalBytes：每次读取都重读磁盘；逐字节
// 相同的内容复用上次校验结果，其他 Store（如另一进程）的提交、篡改内容或
// 改写信封都按新字节完整重新校验，返回的内容与已记住的结果互不共享。
func TestLoadReusesVerificationOnlyForIdenticalBytes(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.Save(Transaction{ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"), Content: map[string]any{"phase": "INTAKE"}}); err != nil {
		t.Fatalf("save: %v", err)
	}
	first, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	original := bytes.Clone(first.Content)
	if !bytes.Equal(store.verified.data, stateBytes(t, store)) {
		t.Fatal("verified bytes are not the current state file")
	}
	first.Content[0] = 'X'
	again, err := store.Load()
	if err != nil || !bytes.Equal(again.Content, original) || again.Revision != 1 {
		t.Fatalf("unchanged state reload = %q, %v; want the original content", again.Content, err)
	}

	other, err := NewStore(store.dir, store.cfg)
	if err != nil {
		t.Fatalf("other store: %v", err)
	}
	if _, err := other.Save(Transaction{ExpectedRevision: 1, ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"), Content: map[string]any{"phase": "DEV"}}); err != nil {
		t.Fatalf("other save: %v", err)
	}
	current, err := store.Load()
	if err != nil || current.Revision != 2 || bytes.Equal(current.Content, original) {
		t.Fatalf("load after another writer = revision %d %q, %v; want revision 2", current.Revision, current.Content, err)
	}
	committed := stateBytes(t, store)

	var doc map[string]any
	if err := json.Unmarshal(committed, &doc); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	doc["content"] = map[string]any{"phase": "SEALED"}
	tampered, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("marshal tampered: %v", err)
	}
	if err := os.WriteFile(store.statePath(), append(tampered, '\n'), 0o600); err != nil {
		t.Fatalf("write tampered: %v", err)
	}
	var integrity *IntegrityMismatchError
	if _, err := store.Load(); !errors.As(err, &integrity) {
		t.Fatalf("tampered content after a verified load = %v, want *IntegrityMismatchError", err)
	}

	if err := os.WriteFile(store.statePath(), committed, 0o600); err != nil {
		t.Fatalf("restore state: %v", err)
	}
	if restored, err := store.Load(); err != nil || restored.Revision != 2 || !bytes.Equal(restored.Content, current.Content) {
		t.Fatalf("restored committed bytes = %v; want revision 2", err)
	}
	writeRawDocument(t, store, func(doc map[string]any) {
		doc["revision"] = 2
		doc["packageDigest"] = "sha256:stale"
	})
	var unsupported *UnsupportedRunVersionError
	if _, err := store.Load(); !errors.As(err, &unsupported) {
		t.Fatalf("changed envelope after a verified load = %v, want *UnsupportedRunVersionError", err)
	}
}

// TestRevisionCASConflict：两个事务携带同一期望 revision，后到者在锁内
// 重读发现 revision 已推进，冲突拒绝且不覆盖第一次提交。
func TestRevisionCASConflict(t *testing.T) {
	store := newTestStore(t)
	first, err := store.Save(Transaction{
		ExpectedRevision: 0, ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"),
		Content: map[string]any{"v": 1},
	})
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	stale, err := store.Save(Transaction{
		ExpectedRevision: 0, ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"),
		Content: map[string]any{"v": 2},
	})
	if err == nil {
		t.Fatalf("stale save accepted with revision %d", stale.Revision)
	}
	var conflict *RevisionConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("stale save error is %v, want *RevisionConflictError", err)
	}
	if conflict.Expected != 0 || conflict.Observed != first.Revision {
		t.Fatalf("conflict pair = (%d, %d), want (0, %d)", conflict.Expected, conflict.Observed, first.Revision)
	}
	snap, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var content map[string]any
	if err := json.Unmarshal(snap.Content, &content); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	if content["v"] != float64(1) {
		t.Fatalf("CAS conflict overwrote committed content: %v", content)
	}
	assertNothingWritten(t, store, stateBytes(t, store))
}

// A new writer reconciles durable input before CAS, so stale content cannot
// replace it. Save and Recover share that boundary under concurrent entry.
func TestSaveReconcilesPendingCommitBeforeCAS(t *testing.T) {
	for _, point := range []FaultPoint{FaultIntentAfter, FaultExecuteBefore, FaultExecuteAfter} {
		for _, concurrent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/concurrent=%t", point, concurrent), func(t *testing.T) {
				store := newTestStore(t)
				baseline := saveOne(t, store, map[string]any{"request": "baseline"})
				original := map[string]any{"request": "original", "barrier": true, "work": "retained"}
				store.cfg.FaultInjector = func(at FaultPoint) error {
					if at == point {
						return &InjectedCrashError{Point: at}
					}
					return nil
				}
				_, err := store.Save(Transaction{ExpectedRevision: baseline.Revision, ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"), Content: original})
				if !errors.Is(err, ErrInjectedCrash) {
					t.Fatalf("original save: %v", err)
				}
				intentBytes, err := os.ReadFile(store.intentPath())
				if err != nil {
					t.Fatal(err)
				}
				var intent intentRecord
				if err := json.Unmarshal(intentBytes, &intent); err != nil {
					t.Fatal(err)
				}
				if intent.ExpectedRevision != baseline.Revision || intent.NextRevision != baseline.Revision+1 {
					t.Fatalf("intent revisions: %+v", intent)
				}
				store.cfg.FaultInjector = nil
				writers := 1
				if concurrent {
					writers = 2
				}
				start := make(chan struct{})
				results := make(chan error, writers+1)
				recoverObserved := make(chan struct{})
				recoveryStore := store
				processLock := transactionLock(store.dir)
				if concurrent {
					cfg := store.cfg
					cfg.AcquireAdmission = func() (func(), error) {
						close(recoverObserved)
						return func() {}, nil
					}
					recoveryStore, err = NewStore(store.dir, cfg)
					if err != nil {
						t.Fatal(err)
					}
					// Hold writers until Recover has observed the durable intent;
					// its clean read path is outside the transaction lock.
					processLock.Lock()
				}
				var group sync.WaitGroup
				for i := 0; i < writers; i++ {
					group.Add(1)
					go func() {
						defer group.Done()
						<-start
						_, err := store.Save(Transaction{ExpectedRevision: baseline.Revision, ExpectedFingerprint: "fp", CollectFingerprint: func() (string, error) {
							return "", fmt.Errorf("stale transaction reached fingerprint collection")
						}, Content: map[string]any{"request": "independent"}})
						var conflict *RevisionConflictError
						if !errors.As(err, &conflict) || conflict.Expected != baseline.Revision || conflict.Observed != intent.NextRevision {
							results <- fmt.Errorf("stale save: %v, want CAS %d/%d", err, baseline.Revision, intent.NextRevision)
						}
					}()
				}
				if concurrent {
					group.Add(1)
					go func() {
						defer group.Done()
						<-start
						report, err := recoveryStore.Recover()
						if err != nil || report.Revision != intent.NextRevision {
							results <- fmt.Errorf("concurrent recover: %+v %v", report, err)
						}
					}()
				}
				close(start)
				if concurrent {
					<-recoverObserved
					processLock.Unlock()
				}
				group.Wait()
				close(results)
				for err := range results {
					t.Error(err)
				}
				snapshot, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				var content map[string]any
				if err := json.Unmarshal(snapshot.Content, &content); err != nil {
					t.Fatal(err)
				}
				if snapshot.Revision != intent.NextRevision || snapshot.ContentDigest != intent.ContentDigest || !reflect.DeepEqual(content, original) {
					t.Fatalf("original durable input changed: %+v content=%v", snapshot, content)
				}
				assertStateDirExact(t, store.dir, stateFileName, lockFileName)
				before := stateBytes(t, store)
				for i := 0; i < 2; i++ {
					report, err := store.Recover()
					if err != nil || report.Outcome != RecoveryClean || report.Revision != snapshot.Revision {
						t.Fatalf("repeat recovery: %+v %v", report, err)
					}
				}
				assertNothingWritten(t, store, before)
				content["independent"] = "accepted after fresh read"
				result, err := store.Save(Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: "fp", CollectFingerprint: staticFingerprint("fp"), Content: content})
				if err != nil || result.Revision != snapshot.Revision+1 {
					t.Fatalf("fresh save: %+v %v", result, err)
				}
				after, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				var actual map[string]any
				if err := json.Unmarshal(after.Content, &actual); err != nil {
					t.Fatal(err)
				}
				if after.Revision != result.Revision || !reflect.DeepEqual(actual, content) {
					t.Fatalf("fresh save lost original or independent content: %v", actual)
				}
			})
		}
	}
}

// TestFingerprintBeforeWriteRejects：写前重验发现外部事实已变，直接拒绝，
// 目录内不落任何协议字节。
func TestFingerprintBeforeWriteRejects(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Save(Transaction{
		ExpectedRevision:    0,
		ExpectedFingerprint: "fp-observed",
		CollectFingerprint:  staticFingerprint("fp-changed"),
		Content:             map[string]any{"v": 1},
	})
	var changed *FingerprintChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("error is %v, want *FingerprintChangedError", err)
	}
	if changed.Committed {
		t.Fatal("before-write rejection must not be committed")
	}
	if changed.Phase != FingerprintPhaseBefore {
		t.Fatalf("phase = %q, want %q", changed.Phase, FingerprintPhaseBefore)
	}
	// 被拒路径不落协议字节；只有持久的锁文件留在目录里。
	assertStateDirExact(t, store.dir, lockFileName)
}

// TestFingerprintAfterWriteCommitsAndReports：写后重验发现外部事实已变，
// 提交仍原子完整（revision 推进、内容落盘、intent 清除），以
// Committed=true 报告对账路径。
func TestFingerprintAfterWriteCommitsAndReports(t *testing.T) {
	store := newTestStore(t)
	res, err := store.Save(Transaction{
		ExpectedRevision:    0,
		ExpectedFingerprint: "fp-observed",
		CollectFingerprint:  flipFingerprint("fp-observed", "fp-drifted"),
		Content:             map[string]any{"v": 1},
	})
	var changed *FingerprintChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("error is %v, want *FingerprintChangedError", err)
	}
	if !changed.Committed {
		t.Fatal("after-write change must report committed")
	}
	if changed.Phase != FingerprintPhaseAfter {
		t.Fatalf("phase = %q, want %q", changed.Phase, FingerprintPhaseAfter)
	}
	if res.Revision != 1 {
		t.Fatalf("committed revision = %d, want 1", res.Revision)
	}
	// 对账路径的实态：状态在档、可读、内容正确、无协议残留。
	snap, err := store.Load()
	if err != nil {
		t.Fatalf("load after committed fingerprint change: %v", err)
	}
	if snap.Revision != 1 {
		t.Fatalf("snapshot revision = %d, want 1", snap.Revision)
	}
	if _, err := os.Stat(store.intentPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("intent remains after committed fingerprint change: %v", err)
	}
}

// TestFingerprintCollectErrorAbortsBeforeWrite：写前收集失败按可重试错误
// 上抛，不写状态。
func TestFingerprintCollectErrorAbortsBeforeWrite(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Save(Transaction{
		ExpectedRevision:    0,
		ExpectedFingerprint: "fp",
		CollectFingerprint:  func() (string, error) { return "", fmt.Errorf("collector down") },
		Content:             map[string]any{"v": 1},
	})
	var changed *FingerprintChangedError
	if err == nil || errors.As(err, &changed) {
		t.Fatalf("collect error mishandled: %v", err)
	}
	// 中止路径不写状态、不留协议字节；只有持久的锁文件留在目录里。
	assertStateDirExact(t, store.dir, lockFileName)
}

// TestSaveAtomicReplaceLeavesNoPartialState：最终文件要么是旧 revision、
// 要么是新 revision 的完整文档——保存后重读必须自洽（信封+摘要+revision
// 一次通过），不存在半新半旧的中间形态。
func TestSaveAtomicReplaceLeavesNoPartialState(t *testing.T) {
	store := newTestStore(t)
	for revision := uint64(0); revision < 3; revision++ {
		res, err := store.Save(Transaction{
			ExpectedRevision:    revision,
			ExpectedFingerprint: "fp",
			CollectFingerprint:  staticFingerprint("fp"),
			Content:             map[string]any{"round": revision},
		})
		if err != nil {
			t.Fatalf("save round %d: %v", revision, err)
		}
		if res.Revision != revision+1 {
			t.Fatalf("round %d revision = %d", revision, res.Revision)
		}
		if _, err := store.Load(); err != nil {
			t.Fatalf("load after round %d: %v", revision, err)
		}
	}
	// 目录里只有最终文件：没有遗留 temp，也没有 intent。
	matches, err := filepath.Glob(filepath.Join(store.dir, tempPrefix+"*"+tempSuffix))
	if err != nil {
		t.Fatalf("glob temps: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover temp files: %v", matches)
	}
}

// TestSaveFaultBoundariesRecoverDeterministically：每个持久边界注入一次
// 进程丢失，重启后的 Recover 必须把状态归入可证明的 clean、recovered
// 或 committed 结论，不能留下不可读的半写状态。
func TestSaveFaultBoundariesRecoverDeterministically(t *testing.T) {
	cases := []struct {
		point    FaultPoint
		outcome  RecoveryOutcome
		revision uint64
	}{
		{FaultIntentBefore, RecoveryClean, 0},
		{FaultTempSyncBefore, RecoveryClean, 0},
		{FaultTempSyncAfter, RecoveryClean, 0},
		{FaultIntentAfter, RecoveryRecovered, 1},
		{FaultExecuteBefore, RecoveryRecovered, 1},
		{FaultExecuteAfter, RecoveryCommitted, 1},
		{FaultObserveBefore, RecoveryCommitted, 1},
		{FaultCommitResponseLost, RecoveryClean, 1},
	}
	for _, tc := range cases {
		t.Run(string(tc.point), func(t *testing.T) {
			dir := t.TempDir()
			store, err := NewStore(dir, Config{
				PackageDigest: testPackageDigest,
				FaultInjector: func(point FaultPoint) error {
					if point == tc.point {
						return &InjectedCrashError{Point: point}
					}
					return nil
				},
			})
			if err != nil {
				t.Fatalf("new faulting store: %v", err)
			}
			_, saveErr := store.Save(Transaction{
				ExpectedRevision:    0,
				ExpectedFingerprint: "fp",
				CollectFingerprint:  staticFingerprint("fp"),
				Content:             map[string]any{"point": tc.point},
			})
			if !errors.Is(saveErr, ErrInjectedCrash) {
				t.Fatalf("save error = %v, want injected crash", saveErr)
			}

			restarted, err := NewStore(dir, testStoreConfig())
			if err != nil {
				t.Fatalf("new restarted store: %v", err)
			}
			report, err := restarted.Recover()
			if err != nil {
				t.Fatalf("recover: %v", err)
			}
			if report.Outcome != tc.outcome || report.Revision != tc.revision {
				t.Fatalf("recovery report = %+v, want outcome=%s revision=%d", report, tc.outcome, tc.revision)
			}
			if tc.revision == 0 {
				if _, err := restarted.Load(); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("load after discarded intent = %v, want fs.ErrNotExist", err)
				}
				return
			}
			snapshot, err := restarted.Load()
			if err != nil {
				t.Fatalf("load recovered state: %v", err)
			}
			if snapshot.Revision != tc.revision {
				t.Fatalf("snapshot revision = %d, want %d", snapshot.Revision, tc.revision)
			}
		})
	}
}

func TestCleanupTerminalRefusesUnknownResidue(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, testStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "unexpected-resource"), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupTerminal(); err == nil || !strings.Contains(err.Error(), "residue remains") {
		t.Fatalf("cleanup residue error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "cleanup.receipt.json"))
	if err != nil || !strings.Contains(string(data), `"residue":true`) {
		t.Fatalf("cleanup residue receipt = %s err=%v", data, err)
	}
}

func TestCleanupTerminalRetainsIssuedMaterialEvidence(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, testStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "materials", "issued-action", "input.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"runId":"run","actionId":"issued-action","document":"confirmed content"}`)
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupTerminal(); err != nil {
		t.Fatal(err)
	}
	receipt, err := os.ReadFile(store.cleanupReceiptPath())
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(dir, testStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, current := range []*Store{store, reopened} {
		if err := current.CleanupTerminal(); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(body, after) {
			t.Fatal("cleanup deleted or rewrote immutable issued input")
		}
		afterReceipt, err := os.ReadFile(current.cleanupReceiptPath())
		if err != nil || !bytes.Equal(receipt, afterReceipt) {
			t.Fatal("completed cleanup replay refreshed its receipt")
		}
	}
}

func TestCleanupTerminalRetainsNativeCheckEvidence(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, testStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	expected := []byte(`{"exit_code":7,"request_digest":"original","streams":{"stdout.log":{"sha256":"proof","size":8}}}`)
	paths := []string{filepath.Join(dir, "checks", "original-operation", "exit.json"), filepath.Join(dir, "native", "original-action", "original-call", "source.json")}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, expected, 0600); err != nil {
			t.Fatal(err)
		}
	}
	lease, err := os.OpenFile(filepath.Join(dir, "executor.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	held, err := lease.Stat()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.CleanupTerminal(); err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			actual, err := os.ReadFile(path)
			if err != nil || string(actual) != string(expected) {
				t.Fatalf("native evidence changed: %s %v", actual, err)
			}
		}
		actual, err := os.Stat(lease.Name())
		if err != nil || !os.SameFile(held, actual) {
			t.Fatal("terminal cleanup replaced the held consumer lease inode", err)
		}
	}
}

func testStoreConfig() Config {
	return Config{PackageDigest: testPackageDigest, RetainedEntries: []string{"request.json", "workflow.json", "materials", "checks", "native", "executor.lock", "slice-guarantee.json", "terminal-summary.json", "terminal-summary.intent.json", "promotion.lock"}, RemovedEntries: []string{"payloads", "slice-receipt.json"}}
}
