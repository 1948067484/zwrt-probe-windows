//go:build windows

package main

import (
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

type comPortInfo struct {
	Port string // e.g. COM3
	Desc string // friendly device description
	Num  int
}

// listCOMPorts enumerates serial ports from the registry so the user does not
// need to memorize COM numbers. Falls back gracefully if keys are missing.
func listCOMPorts() []comPortInfo {
	descs := map[string]string{}

	// Device class "Ports (COM & LPT)" provides PortName + FriendlyName.
	const classKey = `SYSTEM\CurrentControlSet\Control\Class\{4d36e978-e325-11ce-bfc1-08002be10318}`
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, classKey, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE); err == nil {
		if subs, err := k.ReadSubKeyNames(-1); err == nil {
			for _, sub := range subs {
				sk, err := registry.OpenKey(k, sub, registry.QUERY_VALUE)
				if err != nil {
					continue
				}
				port, _, _ := sk.GetStringValue("PortName")
				if port != "" {
					desc, _, _ := sk.GetStringValue("FriendlyName")
					if desc == "" {
						desc, _, _ = sk.GetStringValue("DriverDesc")
					}
					descs[strings.ToUpper(port)] = desc
				}
				_ = sk.Close()
			}
		}
		_ = k.Close()
	}

	// SERIALCOMM lists every serial port that currently exists.
	ports := map[string]bool{}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DEVICEMAP\SERIALCOMM`, registry.QUERY_VALUE); err == nil {
		if names, err := k.ReadValueNames(0); err == nil {
			for _, n := range names {
				if v, _, err := k.GetStringValue(n); err == nil && v != "" {
					key := strings.ToUpper(v)
					ports[key] = true
					if _, ok := descs[key]; !ok {
						descs[key] = n
					}
				}
			}
		}
		_ = k.Close()
	}
	for p := range descs {
		if strings.HasPrefix(p, "COM") {
			ports[p] = true
		}
	}

	out := make([]comPortInfo, 0, len(ports))
	for p := range ports {
		out = append(out, comPortInfo{Port: p, Desc: descs[p], Num: comNumber(p)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Num != out[j].Num {
			return out[i].Num < out[j].Num
		}
		return out[i].Port < out[j].Port
	})
	return out
}

func comNumber(port string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(port), "COM"))
	if err != nil || n <= 0 {
		return 9999
	}
	return n
}
