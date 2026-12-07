package player

// 本文件只放本包的 TestMain 与它对封面选路 seam 的替换：两个 seam 在测试里默认不走代理，生产值留存备用（#130 设计 §5）。

import (
	"net/url"
	"os"
	"reflect"
	"testing"
)

// prodCoverEnvProxy、prodCoverSystemProxy 是 TestMain 替换之前的生产值（包级变量初始化早于 TestMain），供需要生产行为的
// 用例取用。
var prodCoverEnvProxy, prodCoverSystemProxy = coverEnvProxy, coverSystemProxy

// TestMain 把封面选路的两个 seam（环境变量、系统代理）置为「未设代理」：不固定的话，封面用例走哪条路线取决于跑测试那台
// 机器的代理设置（#130 设计 §5）。
func TestMain(m *testing.M) {
	coverEnvProxy = func(*url.URL) (*url.URL, bool, error) { return nil, false, nil }
	coverSystemProxy = func() (coverSysProxy, error) { return coverSysProxy{}, nil }
	os.Exit(m.Run())
}

// 本包测试里两个 seam 必须是 TestMain 换上的「未设代理」桩，不是生产函数。按函数身份比对，不按返回值：本机若没开系统代理，
// 生产函数也返回未设，比返回值测不出 TestMain 漏换。
// 反例：TestMain 漏换任一个 seam，即与生产函数同一身份。
//
// 变异自证（隔离副本实测）：TestMain 里不替换 coverSystemProxy（#130 设计 §5），本例红。
func TestCoverProxySeamsOffInTests(t *testing.T) {
	if reflect.ValueOf(coverEnvProxy).Pointer() == reflect.ValueOf(envCoverProxy).Pointer() {
		t.Error("coverEnvProxy 在测试里仍是生产函数，TestMain 应换成未设代理的桩")
	}
	if reflect.ValueOf(coverSystemProxy).Pointer() == reflect.ValueOf(readSystemProxy).Pointer() {
		t.Error("coverSystemProxy 在测试里仍是生产函数，TestMain 应换成未设代理的桩")
	}
	if p, set, err := coverEnvProxy(mustParseURL(t, "https://cdn.test/a.jpg")); p != nil || set || err != nil {
		t.Errorf("coverEnvProxy 桩 = (%v, %v, %v)，应为 (nil, false, nil)", p, set, err)
	}
	if s, err := coverSystemProxy(); s != (coverSysProxy{}) || err != nil {
		t.Errorf("coverSystemProxy 桩应返回零值与 nil，得到 enable=%v、err=%v", s.enable, err) // 不打 server 原文：漏换时是本机真实设置，可能带账号密码
	}
}

// 两个 seam 的生产值必须是生产函数（envCoverProxy、readSystemProxy）：生产代码不替换它们，只有测试替换（#130 计划 T2）。
// 反例：把生产值写成桩或别的函数，即与生产函数身份不同。
//
// 变异自证（隔离副本实测）：coverSystemProxy 的生产值改为桩，本例红；coverEnvProxy 同。
func TestCoverProxySeamsAreProduction(t *testing.T) {
	if reflect.ValueOf(prodCoverEnvProxy).Pointer() != reflect.ValueOf(envCoverProxy).Pointer() {
		t.Error("coverEnvProxy 的生产值应为 envCoverProxy")
	}
	if reflect.ValueOf(prodCoverSystemProxy).Pointer() != reflect.ValueOf(readSystemProxy).Pointer() {
		t.Error("coverSystemProxy 的生产值应为 readSystemProxy")
	}
}
