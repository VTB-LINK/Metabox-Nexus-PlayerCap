package player

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

// readSystemProxy 只读当前用户的系统代理三值（#130 设计 §4.2）。只读局域网那一份设置，不调 WinHTTP、不经 unsafe；
// 每次下载读一次、不缓存。打不开键、缺 ProxyEnable 按未设代理返回、不报错；其余读取错误原样返回，由调用方按未设代理处理
// 并打一条 Detail。ProxyEnable 为 0 即返回，不读另两值。
func readSystemProxy() (coverSysProxy, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return coverSysProxy{}, nil
	}
	defer k.Close()
	enable, _, err := k.GetIntegerValue("ProxyEnable")
	if errors.Is(err, registry.ErrNotExist) {
		return coverSysProxy{}, nil
	}
	if err != nil {
		return coverSysProxy{}, err
	}
	if enable == 0 {
		return coverSysProxy{}, nil
	}
	server, err := registryString(k, "ProxyServer")
	if err != nil {
		return coverSysProxy{}, err
	}
	override, err := registryString(k, "ProxyOverride")
	if err != nil {
		return coverSysProxy{}, err
	}
	return coverSysProxy{enable: true, server: server, override: override}, nil
}

// registryString 读一个字符串值，值不存在记为空串。
func registryString(k registry.Key, name string) (string, error) {
	v, _, err := k.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return v, err
}
