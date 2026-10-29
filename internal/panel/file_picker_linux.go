package panel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"github.com/godbus/dbus/v5"
)

func selectProgramFile(ctx context.Context, title string) (string, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return "", fmt.Errorf("无法连接桌面文件选择服务（XDG Desktop Portal）：%w", err)
	}
	defer conn.Close()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	sender := strings.ReplaceAll(strings.TrimPrefix(conn.Names()[0], ":"), ".", "_")
	request := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/picker" + hex.EncodeToString(token[:]))
	const service = "org.freedesktop.portal.Desktop"
	const requestInterface = "org.freedesktop.portal.Request"
	signals := make(chan *dbus.Signal, 1)
	conn.Signal(signals)
	defer conn.RemoveSignal(signals)
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchObjectPath(request), dbus.WithMatchInterface(requestInterface), dbus.WithMatchMember("Response")); err != nil {
		return "", err
	}
	options := map[string]dbus.Variant{
		"handle_token": dbus.MakeVariant("picker" + hex.EncodeToString(token[:])),
		"multiple":     dbus.MakeVariant(false),
		"directory":    dbus.MakeVariant(false),
	}
	var handle dbus.ObjectPath
	call := conn.Object(service, "/org/freedesktop/portal/desktop").CallWithContext(ctx, "org.freedesktop.portal.FileChooser.OpenFile", 0, "", title, options)
	if err := call.Store(&handle); err != nil {
		return "", fmt.Errorf("桌面文件选择服务不可用，请检查 XDG Desktop Portal 及其桌面后端：%w", err)
	}
	defer conn.Object(service, handle).Call(requestInterface+".Close", dbus.FlagNoReplyExpected)
	if handle != request {
		return "", fmt.Errorf("file chooser returned a different request")
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-conn.Context().Done():
		return "", fmt.Errorf("desktop file chooser connection closed")
	case response := <-signals:
		if response == nil {
			return "", fmt.Errorf("desktop file chooser connection closed")
		}
		var status uint32
		var result map[string]dbus.Variant
		if err := dbus.Store(response.Body, &status, &result); err != nil {
			return "", err
		}
		if status == 1 {
			return "", nil
		}
		if status != 0 {
			return "", fmt.Errorf("desktop file chooser ended without a selection (response %d)", status)
		}
		uris, ok := result["uris"].Value().([]string)
		if !ok || len(uris) != 1 {
			return "", fmt.Errorf("file chooser must return exactly one file")
		}
		location, err := url.Parse(uris[0])
		if err != nil || location.Scheme != "file" || location.Host != "" && location.Host != "localhost" {
			return "", fmt.Errorf("file chooser did not return a local file")
		}
		return location.Path, nil
	}
}
