package player

// 本文件只测 Windows 上读系统代理的生产实现 readSystemProxy 与注册表原值一致（#130 设计 #58、§4.2）。

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// 调生产 readSystemProxy 读本机的系统代理，与用 registry 包另行读出的原值比对（设计 #58，只读，不改注册表）。
// 预期：不出错（打不开键、缺 ProxyEnable 按未设代理）；ProxyEnable 非 0 时三值与原值一致，为 0 或缺失时返回零值。
// 结果取决于本机设置，CI 的 runner 以 SYSTEM 运行、通常无代理；不靠它覆盖解析逻辑（由纯函数表覆盖）。
// 日志只记开关与长度，不记 ProxyServer 原文（可能带账号密码，§4.8）。
//
// 以下两条只在本机开着系统代理时成立（2026-12-02 本机 ProxyEnable=1）：
// 变异自证（隔离副本实测）：ProxyOverride 读成 ProxyServer 的值（§4.2），本例红。
// 变异自证（隔离副本实测）：ProxyEnable 判反（§4.2），本例红。
func TestReadSystemProxyLive(t *testing.T) {
	got, err := readSystemProxy()
	if err != nil {
		t.Fatalf("readSystemProxy 出错：%v", err)
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		if got != (coverSysProxy{}) {
			t.Errorf("打不开键，readSystemProxy 应返回零值，得到 enable=%v", got.enable)
		}
		t.Logf("本机打不开 Internet Settings 键：%v", err)
		return
	}
	defer k.Close()
	enable, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		t.Fatalf("读 ProxyEnable 出错：%v", err)
	}
	if enable == 0 {
		if got != (coverSysProxy{}) {
			t.Errorf("ProxyEnable 为 0 或缺失，readSystemProxy 应返回零值，得到 enable=%v", got.enable)
		}
		t.Log("本机未开系统代理")
		return
	}
	str := func(name string) string {
		v, _, err := k.GetStringValue(name)
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Fatalf("读 %s 出错：%v", name, err)
		}
		return v
	}
	want := coverSysProxy{enable: true, server: str("ProxyServer"), override: str("ProxyOverride")}
	if got != want {
		t.Errorf("readSystemProxy 与注册表原值不一致：enable %v/%v，server 一致=%v，override 一致=%v",
			got.enable, want.enable, got.server == want.server, got.override == want.override)
	}
	t.Logf("本机开了系统代理：ProxyServer %d 字节，ProxyOverride %d 字节", len(want.server), len(want.override))
}
