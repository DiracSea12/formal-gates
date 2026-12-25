//go:build windows

package harness

import (
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// nativeInstalledExecutable reads Windows' installed-product identity; PATH
// anchors and explicit executable choices remain with the caller.
func nativeInstalledExecutable(product, executable string) string {
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
			key, err := registry.OpenKey(root, `Software\Microsoft\Windows\CurrentVersion\Uninstall`, registry.ENUMERATE_SUB_KEYS|view)
			if err != nil {
				continue
			}
			names, _ := key.ReadSubKeyNames(-1)
			for _, name := range names {
				entry, err := registry.OpenKey(key, name, registry.QUERY_VALUE|view)
				if err != nil {
					continue
				}
				display, _, _ := entry.GetStringValue("DisplayName")
				location, _, _ := entry.GetStringValue("InstallLocation")
				icon, _, _ := entry.GetStringValue("DisplayIcon")
				entry.Close()
				if path := nativeInstalledProductExecutable(product, executable, display, location, icon); path != "" {
					key.Close()
					return path
				}
			}
			key.Close()
		}
	}
	return ""
}

func nativeInstalledProductExecutable(product, executable, display, location, icon string) string {
	display = strings.TrimSuffix(display, " (User)")
	suffix := strings.TrimPrefix(display, product+" ")
	if display != product && (suffix == display || len(suffix) == 0 || suffix[0] < '0' || suffix[0] > '9') {
		return ""
	}
	if location != "" {
		if path := filepath.Join(location, executable); nativeRegularFile(path) {
			return resolveNativePath(path)
		}
	}
	if index := strings.LastIndexByte(icon, ','); index >= 0 {
		if _, err := strconv.Atoi(strings.TrimSpace(icon[index+1:])); err == nil {
			icon = icon[:index]
		}
	}
	icon = strings.Trim(strings.TrimSpace(icon), `"`)
	if !strings.EqualFold(filepath.Base(icon), executable) {
		return ""
	}
	if nativeRegularFile(icon) {
		return resolveNativePath(icon)
	}
	return ""
}
