package main

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type kv struct {
	k string
	v string
}

type setConfig struct {
	ip    string
	gw    string
	dns   []string
	iface string
	flush bool
	dhcp  bool
}

func main() {
	cfg, setMode, err := parseSetArgs()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(2)
	}
	if setMode {
		if err := applySetConfig(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "错误:", err)
			os.Exit(1)
		}
		return
	}

	report := []kv{}

	host, _ := os.Hostname()
	if host == "" {
		host = "(unknown)"
	}
	report = append(report, kv{"Hostname", host})
	report = append(report, kv{"OS", detectOS()})

	// Interfaces and IPs
	ifaces, ifaceErr := collectInterfaces()
	if ifaceErr != nil {
		report = append(report, kv{"Interfaces", "error: " + ifaceErr.Error()})
	} else {
		report = append(report, kv{"Interfaces", ""})
		for _, it := range ifaces {
			report = append(report, kv{"  " + it.name, it.detail})
		}
	}

	// Gateways
	gw4, gw6 := detectGateways()
	if len(gw4) == 0 && len(gw6) == 0 {
		report = append(report, kv{"Default Gateway", "(none found)"})
	} else {
		for _, g := range gw4 {
			report = append(report, kv{"Default Gateway (IPv4)", g})
		}
		for _, g := range gw6 {
			report = append(report, kv{"Default Gateway (IPv6)", g})
		}
	}

	// DNS
	dnsMgr, dnsMgrNotes := detectDNSManager()
	report = append(report, kv{"DNS Manager (detected)", dnsMgr})
	for _, n := range dnsMgrNotes {
		report = append(report, kv{"  note", n})
	}

	resolv := readResolvConf()
	report = append(report, kv{"resolv.conf", resolv.path})
	if resolv.err != nil {
		report = append(report, kv{"  error", resolv.err.Error()})
	} else {
		if len(resolv.nameservers) == 0 {
			report = append(report, kv{"  nameserver", "(none)"})
		}
		for _, ns := range resolv.nameservers {
			report = append(report, kv{"  nameserver", ns})
		}
		if len(resolv.search) > 0 {
			report = append(report, kv{"  search", strings.Join(resolv.search, " ")})
		}
		if len(resolv.options) > 0 {
			report = append(report, kv{"  options", strings.Join(resolv.options, " ")})
		}
	}

	upstreams := detectUpstreamDNS(resolv)
	report = append(report, kv{"DNS Servers (effective)", ""})
	if len(upstreams) == 0 {
		report = append(report, kv{"  ", "(unable to determine; see notes above)"})
	}
	for _, u := range upstreams {
		report = append(report, kv{"  " + u.source, u.value})
	}

	// Configuration source (DHCP vs static/manual)
	report = append(report, kv{"Configuration Source (DHCP/Static)", ""})
	for _, s := range detectConfigSources(resolv, upstreams) {
		report = append(report, s)
	}

	// Network managers
	netMgrs := detectNetworkManagers()
	report = append(report, kv{"Network Manager (detected)", strings.Join(netMgrs, ", ")})

	printReport(report)
}

func printReport(report []kv) {
	width := 0
	for _, r := range report {
		if r.v == "" {
			continue
		}
		if len(r.k) > width {
			width = len(r.k)
		}
	}
	if width > 30 {
		width = 30
	}
	for _, r := range report {
		if r.v == "" {
			fmt.Printf("%s\n", r.k)
			continue
		}
		fmt.Printf("%-*s : %s\n", width, r.k, r.v)
	}
}

type ifaceInfo struct {
	name   string
	detail string
}

func collectInterfaces() ([]ifaceInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	sort.Slice(ifaces, func(i, j int) bool {
		a, b := ifaces[i], ifaces[j]
		aUp := a.Flags&net.FlagUp != 0 && a.Flags&net.FlagLoopback == 0
		bUp := b.Flags&net.FlagUp != 0 && b.Flags&net.FlagLoopback == 0
		if aUp != bUp {
			return aUp
		}
		return a.Name < b.Name
	})

	var out []ifaceInfo
	for _, iface := range ifaces {
		addrs, _ := iface.Addrs()
		flags := []string{}
		if iface.Flags&net.FlagUp != 0 {
			flags = append(flags, "UP")
		}
		if iface.Flags&net.FlagLoopback != 0 {
			flags = append(flags, "LOOPBACK")
		}
		if iface.Flags&net.FlagRunning != 0 {
			flags = append(flags, "RUNNING")
		}
		flagStr := strings.Join(flags, ",")
		if len(addrs) == 0 {
			out = append(out, ifaceInfo{name: iface.Name, detail: fmt.Sprintf("(%s) no addresses", flagStr)})
			continue
		}
		addrStrs := []string{}
		for _, a := range addrs {
			addrStrs = append(addrStrs, a.String())
		}
		out = append(out, ifaceInfo{name: iface.Name, detail: fmt.Sprintf("(%s) %s", flagStr, strings.Join(addrStrs, ", "))})
	}
	return out, nil
}

func detectGateways() ([]string, []string) {
	gw4 := defaultGatewaysFromIP("-4")
	gw6 := defaultGatewaysFromIP("-6")
	if len(gw4) == 0 {
		gw4 = defaultGatewaysFromProc()
	}
	if len(gw6) == 0 {
		gw6 = defaultGatewaysFromProcIPv6()
	}
	return uniq(gw4), uniq(gw6)
}

func defaultGatewaysFromIP(family string) []string {
	if !commandExists("ip") {
		return nil
	}
	out, err := runCmd("ip", family, "route", "show", "default")
	if err != nil {
		return nil
	}
	var res []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		res = append(res, l)
	}
	return res
}

func defaultGatewaysFromProc() []string {
	// /proc/net/route fields: Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return nil
	}
	defer f.Close()
	var res []string
	s := bufio.NewScanner(f)
	first := true
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		if first {
			first = false
			continue // header
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		iface := fields[0]
		dest := fields[1]
		gwHex := fields[2]
		flagsHex := fields[3]
		if dest != "00000000" {
			continue
		}
		flags, err := strconv.ParseInt(flagsHex, 16, 64)
		if err != nil {
			continue
		}
		// RTF_GATEWAY = 0x2
		if flags&0x2 == 0 {
			continue
		}
		gw := hexToIPv4(gwHex)
		if gw == "" || gw == "0.0.0.0" {
			continue
		}
		res = append(res, fmt.Sprintf("default via %s dev %s (from /proc/net/route)", gw, iface))
	}
	return res
}

func defaultGatewaysFromProcIPv6() []string {
	// /proc/net/ipv6_route: dest dest_prefix src src_prefix next_hop metric refcnt use flags iface
	f, err := os.Open("/proc/net/ipv6_route")
	if err != nil {
		return nil
	}
	defer f.Close()
	var res []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(strings.TrimSpace(s.Text()))
		if len(fields) < 10 {
			continue
		}
		dest := fields[0]
		destPrefix := fields[1]
		nextHop := fields[4]
		iface := fields[9]
		if dest != "00000000000000000000000000000000" || destPrefix != "00" {
			continue
		}
		gw := hexToIPv6(nextHop)
		if gw == "" || gw == "::" {
			continue
		}
		res = append(res, fmt.Sprintf("default via %s dev %s (from /proc/net/ipv6_route)", gw, iface))
	}
	return res
}

func hexToIPv4(h string) string {
	if len(h) != 8 {
		return ""
	}
	b := make([]byte, 4)
	for i := 0; i < 4; i++ {
		v, err := strconv.ParseUint(h[i*2:i*2+2], 16, 8)
		if err != nil {
			return ""
		}
		b[i] = byte(v)
	}
	// /proc/net/route stores in little-endian
	return fmt.Sprintf("%d.%d.%d.%d", b[3], b[2], b[1], b[0])
}

func hexToIPv6(h string) string {
	if len(h) != 32 {
		return ""
	}
	b := make([]byte, 16)
	for i := 0; i < 16; i++ {
		v, err := strconv.ParseUint(h[i*2:i*2+2], 16, 8)
		if err != nil {
			return ""
		}
		b[i] = byte(v)
	}
	ip := net.IP(b)
	return ip.String()
}

func runCmd(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(buf.String()))
	}
	return buf.String(), nil
}

func commandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func systemctlIsActive(unit string) string {
	if !commandExists("systemctl") {
		return "unknown (systemctl not found)"
	}
	out, err := exec.Command("systemctl", "is-active", unit).Output()
	s := strings.TrimSpace(string(out))
	if err != nil {
		if s == "" {
			return "unknown"
		}
		return s
	}
	if s == "" {
		return "unknown"
	}
	return s
}

func detectOS() string {
	// Android
	if v := strings.TrimSpace(getprop("ro.build.version.release")); v != "" {
		name := strings.TrimSpace(getprop("ro.product.model"))
		if name == "" {
			name = "Android"
		}
		return fmt.Sprintf("Android %s (%s)", v, name)
	}
	if _, err := os.Stat("/system/build.prop"); err == nil {
		return "Android (build.prop present)"
	}
	// OpenWRT
	if b, err := os.ReadFile("/etc/openwrt_release"); err == nil {
		m := parseOSReleaseLike(string(b))
		desc := m["DISTRIB_DESCRIPTION"]
		if desc == "" {
			desc = m["DISTRIB_ID"] + " " + m["DISTRIB_RELEASE"]
		}
		desc = strings.Trim(desc, "'\" ")
		if desc != "" {
			return desc
		}
		return "OpenWrt"
	}
	// Generic os-release
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		m := parseOSReleaseLike(string(b))
		if p := strings.Trim(m["PRETTY_NAME"], "\"'"); p != "" {
			return p
		}
	}
	return "Linux (unknown distro)"
}

func parseOSReleaseLike(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func getprop(key string) string {
	if !commandExists("getprop") {
		return ""
	}
	out, err := exec.Command("getprop", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func detectNetworkManagers() []string {
	var found []string
	nm := systemctlIsActive("NetworkManager")
	if nm == "active" {
		found = append(found, "NetworkManager (active)")
	}
	nn := systemctlIsActive("systemd-networkd")
	if nn == "active" {
		found = append(found, "systemd-networkd (active)")
	}
	if commandExists("ubus") || fileExists("/etc/config/network") {
		// OpenWRT's netifd
		if pidof("netifd") || commandExists("ubus") {
			found = append(found, "netifd/OpenWrt (present)")
		}
	}
	if _, err := os.Stat("/etc/netplan"); err == nil {
		matches, _ := filepath.Glob("/etc/netplan/*.yaml")
		matches2, _ := filepath.Glob("/etc/netplan/*.yml")
		if len(matches)+len(matches2) > 0 {
			found = append(found, "netplan (config present)")
		}
	}
	if _, err := os.Stat("/etc/network/interfaces"); err == nil {
		found = append(found, "ifupdown (/etc/network/interfaces present)")
	}
	for _, p := range []string{"dhclient", "dhcpcd", "udhcpc", "wickedd", "connmand"} {
		if pidof(p) {
			found = append(found, p+" (running)")
		}
	}
	if len(found) == 0 {
		statuses := []string{}
		if commandExists("systemctl") {
			statuses = append(statuses, "NetworkManager="+systemctlIsActive("NetworkManager"))
			statuses = append(statuses, "systemd-networkd="+systemctlIsActive("systemd-networkd"))
		}
		if len(statuses) > 0 {
			found = append(found, "none active ("+strings.Join(statuses, ", ")+")")
		} else {
			found = append(found, "unknown")
		}
	}
	return uniq(found)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func pidof(name string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid := e.Name()
		if pid == "" || pid[0] < '0' || pid[0] > '9' {
			continue
		}
		cmd, err := os.ReadFile(filepath.Join("/proc", pid, "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(cmd)) == name {
			return true
		}
	}
	return false
}

type resolvConf struct {
	path        string
	nameservers []string
	search      []string
	options     []string
	err         error
}

func readResolvConf() resolvConf {
	// Try common locations. Prefer /etc/resolv.conf as canonical.
	candidates := []string{
		"/etc/resolv.conf",
	}
	// On Android, resolv.conf may be absent; also check common alternates.
	for _, p := range []string{"/tmp/resolv.conf", "/tmp/resolv.conf.d/resolv.conf.auto", "/run/dnsmasq/resolv.conf"} {
		if fileExists(p) {
			candidates = append(candidates, p)
		}
	}

	path := candidates[0]
	// If /etc/resolv.conf doesn't exist but an alternate does, use alternate.
	if !fileExists(path) {
		for _, p := range candidates[1:] {
			if fileExists(p) {
				path = p
				break
			}
		}
	}

	rc := resolvConf{path: path}
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err2 := os.Readlink(path)
		if err2 == nil {
			rc.path = fmt.Sprintf("%s -> %s", path, target)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		// Android fallback: getprop net.dns*
		if dns := androidDNSFromGetprop(); len(dns) > 0 {
			rc.err = fmt.Errorf("no %s; using Android getprop DNS", path)
			rc.nameservers = dns
			return rc
		}
		rc.err = err
		return rc
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver":
			rc.nameservers = append(rc.nameservers, fields[1])
		case "search":
			rc.search = append(rc.search, fields[1:]...)
		case "domain":
			if len(rc.search) == 0 {
				rc.search = append(rc.search, fields[1])
			}
		case "options":
			rc.options = append(rc.options, fields[1:]...)
		}
	}
	rc.err = s.Err()
	rc.nameservers = uniq(rc.nameservers)

	// If resolv.conf exists but has no nameservers on Android, try getprop.
	if len(rc.nameservers) == 0 {
		if dns := androidDNSFromGetprop(); len(dns) > 0 {
			rc.nameservers = dns
		}
	}
	return rc
}

func androidDNSFromGetprop() []string {
	if !commandExists("getprop") {
		return nil
	}
	var out []string
	for _, key := range []string{"net.dns1", "net.dns2", "net.dns3", "net.dns4"} {
		v := getprop(key)
		if v != "" && v != "0.0.0.0" {
			out = append(out, v)
		}
	}
	// Some Android versions expose more via dumpsys-like props; getprop list is expensive.
	return uniq(out)
}

type dnsSource struct {
	source string
	value  string
}

func detectDNSManager() (string, []string) {
	var notes []string
	resolvedActive := systemctlIsActive("systemd-resolved")
	resolvTarget := ""
	if target, err := os.Readlink("/etc/resolv.conf"); err == nil {
		resolvTarget = target
		notes = append(notes, "/etc/resolv.conf symlink -> "+target)
	}

	manager := "unknown"
	switch {
	case resolvedActive == "active" && (strings.Contains(resolvTarget, "systemd/resolve") || resolvTarget == ""):
		manager = "systemd-resolved"
	case resolvedActive == "active":
		manager = "systemd-resolved (active, but resolv.conf not pointing to it)"
	case pidof("dnsmasq"):
		manager = "dnsmasq (local resolver/caching)"
	case pidof("unbound"):
		manager = "unbound (local resolver)"
	case pidof("stubby"):
		manager = "stubby (DNS-over-TLS stub resolver)"
	case fileExists("/etc/openwrt_release") && commandExists("ubus"):
		manager = "OpenWrt dnsmasq/ubus (typical)"
	case commandExists("getprop") && getprop("net.dns1") != "":
		manager = "Android system properties (getprop net.dns*)"
	case resolvTarget != "":
		manager = "resolv.conf managed via symlink (" + resolvTarget + ")"
	default:
		if fileExists("/etc/resolv.conf") {
			manager = "static /etc/resolv.conf (or managed by DHCP hook)"
		} else {
			manager = "unknown (no /etc/resolv.conf found)"
		}
	}

	if commandExists("nmcli") {
		out, err := runCmd("nmcli", "-g", "dns", "general", "status")
		if err == nil && strings.TrimSpace(out) != "" {
			notes = append(notes, "NetworkManager dns mode: "+strings.TrimSpace(out))
		}
	}
	if resolvedActive != "unknown (systemctl not found)" {
		notes = append(notes, "systemd-resolved service: "+resolvedActive)
	}
	// OpenWRT hint
	if fileExists("/tmp/resolv.conf.d/resolv.conf.auto") {
		notes = append(notes, "OpenWrt resolver file present: /tmp/resolv.conf.d/resolv.conf.auto")
	}
	return manager, notes
}

func detectUpstreamDNS(rc resolvConf) []dnsSource {
	var out []dnsSource

	if commandExists("resolvectl") && systemctlIsActive("systemd-resolved") == "active" {
		out = append(out, parseResolvectlStatus()...)
		if len(out) == 0 {
			out = append(out, parseResolvectlDns()...)
		}
	}
	if len(out) > 0 {
		return uniqDNS(out)
	}

	// Fallback: nameservers from resolv.conf / getprop
	localStubSeen := false
	for _, ns := range rc.nameservers {
		label := "resolv.conf"
		if isLocalStub(ns) {
			localStubSeen = true
			label = "resolv.conf (local stub)"
			out = append(out, dnsSource{source: label, value: ns + "  [local stub; upstream not exposed]"})
			continue
		}
		out = append(out, dnsSource{source: label, value: ns})
	}

	// If we only saw a local stub, try common upstream files (no shell commands needed).
	if localStubSeen {
		for _, p := range []string{
			"/run/systemd/resolve/resolv.conf",      // systemd-resolved upstream list
			"/run/systemd/resolve/stub-resolv.conf", // sometimes useful
			"/tmp/resolv.conf.d/resolv.conf.auto",   // OpenWrt
			"/tmp/resolv.conf.auto",                 // OpenWrt alt
		} {
			if !fileExists(p) {
				continue
			}
			alt := readResolvConfPath(p)
			for _, ns := range alt.nameservers {
				if isLocalStub(ns) {
					continue
				}
				out = append(out, dnsSource{source: "file:" + p, value: ns})
			}
		}
	}

	// Android getprop fallback if nothing else
	if len(out) == 0 || (len(out) == 1 && strings.Contains(out[0].source, "local stub")) {
		for _, ns := range androidDNSFromGetprop() {
			out = append(out, dnsSource{source: "getprop", value: ns})
		}
	}
	return uniqDNS(out)
}

func readResolvConfPath(path string) resolvConf {
	rc := resolvConf{path: path}
	f, err := os.Open(path)
	if err != nil {
		rc.err = err
		return rc
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "nameserver":
			rc.nameservers = append(rc.nameservers, fields[1])
		case "search":
			rc.search = append(rc.search, fields[1:]...)
		case "domain":
			if len(rc.search) == 0 {
				rc.search = append(rc.search, fields[1])
			}
		case "options":
			rc.options = append(rc.options, fields[1:]...)
		}
	}
	rc.err = s.Err()
	rc.nameservers = uniq(rc.nameservers)
	return rc
}

func parseResolvectlStatus() []dnsSource {
	outText, err := runCmd("resolvectl", "status")
	if err != nil {
		return nil
	}
	type linkDNS struct {
		current string
		servers []string
	}
	byLink := map[string]*linkDNS{}
	var order []string
	var currentLink string
	sc := bufio.NewScanner(strings.NewReader(outText))
	reLink := regexp.MustCompile(`^Link\s+\d+\s+\(([^)]+)\)`)
	for sc.Scan() {
		line := sc.Text()
		trim := strings.TrimSpace(line)
		if m := reLink.FindStringSubmatch(trim); m != nil {
			currentLink = m[1]
			if _, ok := byLink[currentLink]; !ok {
				byLink[currentLink] = &linkDNS{}
				order = append(order, currentLink)
			}
			continue
		}
		if strings.HasPrefix(trim, "Current DNS Server:") {
			val := strings.TrimSpace(strings.TrimPrefix(trim, "Current DNS Server:"))
			if val != "" {
				if _, ok := byLink[currentLink]; !ok {
					byLink[currentLink] = &linkDNS{}
					order = append(order, currentLink)
				}
				byLink[currentLink].current = val
			}
		} else if strings.HasPrefix(trim, "DNS Servers:") {
			val := strings.TrimSpace(strings.TrimPrefix(trim, "DNS Servers:"))
			if val != "" {
				if _, ok := byLink[currentLink]; !ok {
					byLink[currentLink] = &linkDNS{}
					order = append(order, currentLink)
				}
				byLink[currentLink].servers = append(byLink[currentLink].servers, strings.Fields(val)...)
			}
		}
	}
	var out []dnsSource
	for _, link := range order {
		info := byLink[link]
		values := info.servers
		if len(values) == 0 && info.current != "" {
			values = []string{info.current}
		}
		label := "resolvectl"
		if link != "" {
			label = fmt.Sprintf("resolvectl [%s]", link)
		}
		for _, v := range uniq(values) {
			out = append(out, dnsSource{source: label, value: v})
		}
	}
	return out
}

func parseResolvectlDns() []dnsSource {
	outText, err := runCmd("resolvectl", "dns")
	if err != nil {
		return nil
	}
	var out []dnsSource
	sc := bufio.NewScanner(strings.NewReader(outText))
	re := regexp.MustCompile(`^(Global|Link\s+\d+\s+\(([^)]+)\)):\s*(.*)$`)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		m := re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		scope := m[1]
		iface := m[2]
		rest := strings.TrimSpace(m[3])
		if rest == "" {
			continue
		}
		label := "resolvectl dns [Global]"
		if iface != "" {
			label = fmt.Sprintf("resolvectl dns [%s]", iface)
		} else if strings.HasPrefix(scope, "Link") {
			label = "resolvectl dns [" + scope + "]"
		}
		for _, f := range strings.Fields(rest) {
			out = append(out, dnsSource{source: label, value: f})
		}
	}
	return out
}

func isLocalStub(ns string) bool {
	ip := net.ParseIP(ns)
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func uniqDNS(in []dnsSource) []dnsSource {
	seen := map[string]bool{}
	var out []dnsSource
	for _, s := range in {
		k := s.source + "|" + s.value
		if s.value == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ic := strings.Contains(out[i].source, "current")
		jc := strings.Contains(out[j].source, "current")
		if ic != jc {
			return ic
		}
		return out[i].source < out[j].source
	})
	return out
}

// ---------------------------------------------------------------------------
// Setting IP / gateway / DNS
// ---------------------------------------------------------------------------

func parseSetArgs() (setConfig, bool, error) {
	var cfg setConfig
	var dnsRaw string

	fs := flag.NewFlagSet(filepath.Base(os.Args[0]), flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { printUsage(fs.Name()) }
	fs.StringVar(&cfg.ip, "ip", "", "set IP address (optionally with prefix, e.g. 192.168.1.10/24)")
	fs.StringVar(&cfg.gw, "gw", "", "set default gateway (selects the interface connected to the gateway when -iface is omitted)")
	fs.StringVar(&dnsRaw, "dns", "", "set DNS servers, separated by comma (applies to all usable interfaces when -iface is omitted)")
	fs.StringVar(&cfg.iface, "iface", "", "interface to configure (default: -ip/-gw use the detected/default-route interface; -dns/-dhcp use all usable interfaces)")
	fs.BoolVar(&cfg.flush, "flush", false, "flush existing global addresses of the same family before setting IP")
	fs.BoolVar(&cfg.dhcp, "dhcp", false, "obtain IP, gateway and DNS via DHCP (fallback to previous values if DHCP fails)")

	if err := fs.Parse(normalizeSetArgs(os.Args[1:])); err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		return cfg, false, err
	}

	if dnsRaw != "" {
		dns, err := parseDNSParam(dnsRaw)
		if err != nil {
			return cfg, false, err
		}
		cfg.dns = dns
	}

	if len(fs.Args()) > 0 {
		return cfg, false, fmt.Errorf("无法识别的参数: %s", strings.Join(fs.Args(), " "))
	}

	setMode := cfg.ip != "" || cfg.gw != "" || len(cfg.dns) > 0 || cfg.iface != "" || cfg.flush || cfg.dhcp
	if setMode && cfg.ip == "" && cfg.gw == "" && len(cfg.dns) == 0 && !cfg.dhcp {
		return cfg, false, fmt.Errorf("请至少指定 -ip、-gw、-dns 或 -dhcp 中的一项")
	}
	if cfg.dhcp && (cfg.ip != "" || cfg.gw != "" || len(cfg.dns) > 0) {
		return cfg, false, fmt.Errorf("-dhcp 不能与 -ip、-gw、-dns 同时使用")
	}
	if cfg.flush && cfg.ip == "" {
		return cfg, false, fmt.Errorf("-flush 只能与 -ip 一起使用")
	}
	return cfg, setMode, nil
}

// normalizeSetArgs supports the shorthand `-gw -dns 1.2.3.4` meaning "set both
// gateway and DNS to the same value". It rewrites args before flag parsing so
// flag's normal "-flag value" behavior doesn't consume "-dns" as -gw's value.
func normalizeSetArgs(args []string) []string {
	out := make([]string, 0, len(args)+1)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-gw" || a == "--gw" {
			// -gw -dns <value>  =>  -gw <value> -dns <value>
			if i+2 < len(args) && (args[i+1] == "-dns" || args[i+1] == "--dns") && isFlagValueToken(args[i+2]) {
				out = append(out, a, args[i+2], args[i+1], args[i+2])
				i += 2
				continue
			}
		}
		if a == "-dns" || a == "--dns" {
			// -dns -gw <value>  =>  -dns <value> -gw <value>
			if i+2 < len(args) && (args[i+1] == "-gw" || args[i+1] == "--gw") && isFlagValueToken(args[i+2]) {
				out = append(out, a, args[i+2], args[i+1], args[i+2])
				i += 2
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func isFlagValueToken(s string) bool {
	if s == "" || s == "--" {
		return false
	}
	// Treat "-1..." as a value only if it doesn't look like a known flag name;
	// in practice our values (IPs) don't start with '-'.
	return !strings.HasPrefix(s, "-")
}

func printUsage(name string) {
	fmt.Fprintf(os.Stderr, `用法:
  %s
      显示当前网络信息（IP、网关、DNS、DHCP/静态来源等）

  %s [选项]
      设置 IP / 网关 / DNS，可以只指定其中一项，也可以同时指定多项。

选项:
  -ip string
        设置 IP 地址，可带前缀，例如 192.168.1.10/24。
        不带前缀时会沿用该网卡当前同族地址的前缀；无法推断时 IPv4 用 /24、IPv6 用 /64。
  -gw string
        设置默认网关，例如 192.168.1.1（支持 IPv4 / IPv6）。
        未指定 -iface 时，自动选择与网关同网段的网卡，并把其他网卡的默认路由移除，
        确保系统中只有一个生效的默认网关。
  -dns string
        设置 DNS，多个用逗号或空格分隔，例如 8.8.8.8,1.1.1.1。
        未指定 -iface 时会应用到所有可用网卡。
  -iface string
        指定网卡（例如 eth0）。未指定时 -ip/-gw 使用默认路由网卡，
        而 -dns/-dhcp 应用到所有可用网卡。
  -flush
        设置 IP 前先清空该网卡上同族的全局地址（谨慎使用，可能中断当前连接）。
  -dhcp
        通过 DHCP 获取 IP、网关和 DNS；若 DHCP 失败，将回退到设置前的值。
        未指定 -iface 时会对所有可用网卡分别执行 DHCP。
  -h, --help
        显示本帮助。

注意:
  - 修改 IP/网关/DNS 需要 root 权限，请使用 sudo 运行，例如：
      sudo %s -ip 192.168.1.10/24 -gw 192.168.1.1 -dns 8.8.8.8,1.1.1.1
  - 可用简写同时设置相同的网关和 DNS，例如：
      sudo %s -gw -dns 192.168.10.3
  - 不带任何参数时只显示信息，不会修改任何配置。
  - 通过 systemd-resolved 设置的 DNS 通常只在当前运行状态生效，重启后可能恢复。
`, name, name, name, name)
}

func parseDNSParam(s string) ([]string, error) {
	s = strings.ReplaceAll(s, ",", " ")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return nil, fmt.Errorf("-dns 不能为空")
	}
	for _, f := range fields {
		if net.ParseIP(f) == nil {
			return nil, fmt.Errorf("无效的 DNS 地址: %s", f)
		}
	}
	return uniq(fields), nil
}

func requireRoot() error {
	if os.Geteuid() == 0 {
		return nil
	}
	return fmt.Errorf("权限不足：修改 IP/网关/DNS 需要 root 权限。\n请在命令前加 sudo 后重试（Android 上请先 su），例如：\n  sudo %s %s",
		filepath.Base(os.Args[0]), strings.Join(os.Args[1:], " "))
}

func applySetConfig(cfg setConfig) error {
	if err := requireRoot(); err != nil {
		return err
	}

	explicitIface := strings.TrimSpace(cfg.iface) != ""
	iface := strings.TrimSpace(cfg.iface)
	if explicitIface {
		iface = resolveInterfaceName(iface)
	}

	// IP operates on a single interface. Without -iface, use the interface
	// that currently carries the default route.
	if !explicitIface && cfg.ip != "" {
		iface = defaultRouteInterface()
		if iface == "" {
			return fmt.Errorf("无法自动检测默认路由网卡，请用 -iface 指定网卡（例如 -iface eth0）")
		}
	}
	if iface != "" {
		if _, err := net.InterfaceByName(iface); err != nil {
			return fmt.Errorf("网卡不存在: %s", iface)
		}
	}

	// Without -iface, DNS/DHCP still apply to every usable interface. A
	// default gateway, however, is a host-wide route: it must have exactly one
	// owner, otherwise multiple NICs on the same subnet fight over "default".
	var allIfaces []string
	if !explicitIface && (cfg.gw != "" || len(cfg.dns) > 0 || cfg.dhcp) {
		allIfaces = configurableInterfaces()
		if len(allIfaces) == 0 {
			return fmt.Errorf("未找到可配置的网卡，请用 -iface 指定网卡（例如 -iface eth0）")
		}
	}
	var targetIfaces []string
	if explicitIface {
		targetIfaces = []string{iface}
	} else {
		targetIfaces = allIfaces
	}

	var gwIfaces []string
	if cfg.gw != "" {
		switch {
		case explicitIface:
			gwIfaces = []string{iface}
		case cfg.ip != "" && iface != "":
			// -ip and -gw were given together; keep them on the same link.
			gwIfaces = []string{iface}
		default:
			selected := selectGatewayInterface(cfg.gw, allIfaces, defaultRouteInterface())
			if selected == "" {
				return fmt.Errorf("无法确定网关 %s 应使用的网卡，请用 -iface 指定网卡（例如 -iface eth0）", cfg.gw)
			}
			gwIfaces = []string{selected}
		}
	}

	// Validate everything before changing anything.
	var cidr string
	if cfg.ip != "" {
		var err error
		cidr, err = normalizeCIDR(cfg.ip, iface)
		if err != nil {
			return err
		}
	}
	if cfg.gw != "" && net.ParseIP(cfg.gw) == nil {
		return fmt.Errorf("无效的网关地址: %s", cfg.gw)
	}
	if (cidr != "" || cfg.gw != "") && !commandExists("ip") {
		return fmt.Errorf("未找到 ip 命令，无法设置 IP 或网关")
	}
	if len(cfg.dns) > 0 {
		for _, t := range dnsApplyTargets(targetIfaces) {
			if err := preflightDNS(t); err != nil {
				return err
			}
		}
	}

	// Old ipconfig prototypes wrote /etc/netplan/99-lan-gateway.yaml. That
	// file keeps re-adding a static default route and DNS on every netplan
	// run, which is exactly what makes later overrides look duplicated. Migrate
	// it once, keeping a backup, before writing the current format.
	if cfg.gw != "" || len(cfg.dns) > 0 || cfg.dhcp {
		if removed, backup := migrateLegacyNetplanOverride(); removed {
			fmt.Printf("已迁移旧版配置    : 移除 %s（备份: %s）\n", legacyNetplanOverride, backup)
		}
	}

	// Persist DNS/gateway overrides through the manager that owns each link
	// before touching runtime state. Reactivating a managed link can reset
	// addresses, so this must happen before setInterfaceIP().
	persisted := map[string]persistOutcome{}
	if cfg.dhcp {
		if removed := removeOverrides(targetIfaces, !explicitIface); len(removed) > 0 {
			fmt.Printf("已移除持久覆盖    : %s\n", strings.Join(removed, ", "))
		}
	} else if cfg.gw != "" || len(cfg.dns) > 0 {
		persisted = persistOverrides(gwIfaces, targetIfaces, cfg.gw, cfg.dns, !explicitIface)
		var names []string
		for name, oc := range persisted {
			what := "DNS+网关"
			if oc.dns && !oc.gw {
				what = "DNS"
			} else if !oc.dns && oc.gw {
				what = "网关"
			}
			names = append(names, name+"("+what+")")
		}
		sort.Strings(names)
		if len(names) > 0 {
			fmt.Printf("已写入持久配置    : %s\n", strings.Join(names, ", "))
		}
	}

	if cidr != "" {
		if err := setInterfaceIP(iface, cidr, cfg.flush); err != nil {
			return err
		}
		fmt.Printf("已设置 IP        : %s (网卡 %s)\n", cidr, iface)
	}

	if cfg.gw != "" {
		var clearIfaces []string
		if !explicitIface {
			// A host-wide gateway change replaces every default route on the
			// usable links, so the requested gateway is the only effective one.
			clearIfaces = allIfaces
		}
		for _, t := range gwIfaces {
			if err := setDefaultGateway(t, cfg.gw, clearIfaces); err != nil {
				return err
			}
		}
		fmt.Printf("已设置默认网关    : %s\n", cfg.gw)
		if len(gwIfaces) > 0 && gwIfaces[0] != "" {
			fmt.Printf("  应用到网卡      : %s\n", strings.Join(gwIfaces, ", "))
		}
	}

	if len(cfg.dns) > 0 {
		for _, t := range dnsApplyTargets(targetIfaces) {
			method, err := setDNSServers(t, cfg.dns, persisted[t].dns)
			if err != nil {
				return err
			}
			fmt.Printf("已设置 DNS        : %s\n", strings.Join(cfg.dns, ", "))
			if t != "" {
				fmt.Printf("  应用到网卡      : %s\n", t)
			}
			fmt.Printf("DNS 生效方式      : %s\n", method)
		}
	}

	if cfg.dhcp {
		for _, t := range targetIfaces {
			if err := applyDHCPWithFallback(t); err != nil {
				return err
			}
			fmt.Printf("已通过 DHCP 获取配置 (网卡 %s)\n", t)
		}
	}
	return nil
}

func defaultRouteInterface() string {
	if commandExists("ip") {
		if out, err := runCmd("ip", "route", "show", "default"); err == nil {
			for _, line := range strings.Split(out, "\n") {
				if dev := routeLineDev(line); dev != "" {
					return dev
				}
			}
		}
	}
	// Fallback: /proc/net/route (IPv4)
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	first := true
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "00000000" {
			return fields[0]
		}
	}
	return ""
}

// configurableInterfaces lists interfaces that should receive gateway/DNS
// settings when -iface is not specified. Loopback, down, address-less and
// obviously virtual interfaces are skipped.
func configurableInterfaces() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		if isLikelyVirtualIface(iface.Name) {
			continue
		}
		if addrs, err := iface.Addrs(); err != nil || len(addrs) == 0 {
			continue
		}
		out = append(out, iface.Name)
	}
	sort.Strings(out)
	return out
}

func routeLineDev(line string) string {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "dev" {
			return fields[i+1]
		}
	}
	return ""
}

func routeLineGateway(line string) string {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "via" {
			return fields[i+1]
		}
	}
	return ""
}

func resolveInterfaceName(name string) string {
	if name == "" {
		return ""
	}
	if _, err := net.InterfaceByName(name); err == nil {
		return name
	}
	// OpenWrt may use the UCI interface name (e.g. "lan") instead of the Linux device (e.g. "br-lan").
	if isOpenWrt() && commandExists("uci") {
		out, err := runCmd("uci", "-q", "show", "network")
		if err == nil {
			var devs []string
			for _, line := range strings.Split(out, "\n") {
				line = strings.TrimSpace(line)
				if !strings.HasPrefix(line, "network.") {
					continue
				}
				key, val, ok := strings.Cut(strings.TrimPrefix(line, "network."), "=")
				if !ok {
					continue
				}
				sec, opt, _ := strings.Cut(key, ".")
				if sec != name || (opt != "device" && opt != "ifname") {
					continue
				}
				val = strings.Trim(val, "'\"")
				devs = append(devs, strings.Fields(val)...)
			}
			for _, d := range devs {
				if _, err := net.InterfaceByName(d); err == nil {
					return d
				}
			}
		}
	}
	return name
}

func normalizeCIDR(s, iface string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("IP 地址不能为空")
	}
	if strings.Contains(s, "/") {
		ip, ipnet, err := net.ParseCIDR(s)
		if err != nil {
			return "", fmt.Errorf("无效的 IP/前缀: %s (%v)", s, err)
		}
		ones, _ := ipnet.Mask.Size()
		return fmt.Sprintf("%s/%d", ip.String(), ones), nil
	}

	ip := net.ParseIP(s)
	if ip == nil {
		return "", fmt.Errorf("无效的 IP 地址: %s", s)
	}
	v4 := ip.To4() != nil
	if v4 {
		ip = ip.To4()
	}
	prefix := ifacePrefixLen(iface, v4)
	if prefix < 0 {
		if v4 {
			prefix = 24
		} else {
			prefix = 64
		}
	}
	return fmt.Sprintf("%s/%d", ip.String(), prefix), nil
}

func ifacePrefixLen(name string, v4 bool) int {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return -1
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return -1
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if (ipnet.IP.To4() != nil) != v4 {
			continue
		}
		ones, _ := ipnet.Mask.Size()
		return ones
	}
	return -1
}

func setInterfaceIP(iface, cidr string, flush bool) error {
	if !commandExists("ip") {
		return fmt.Errorf("未找到 ip 命令，无法设置 IP 地址")
	}
	if flush {
		family := "-4"
		if ip, _, err := net.ParseCIDR(cidr); err == nil && ip.To4() == nil {
			family = "-6"
		}
		if _, err := runCmd("ip", family, "addr", "flush", "dev", iface, "scope", "global"); err != nil {
			return fmt.Errorf("清空网卡 %s 的地址失败: %v", iface, err)
		}
	}
	if _, err := runCmd("ip", "link", "set", "dev", iface, "up"); err != nil {
		return fmt.Errorf("启用网卡 %s 失败: %v", iface, err)
	}
	if _, err := runCmd("ip", "addr", "replace", cidr, "dev", iface); err != nil {
		return fmt.Errorf("设置 IP 失败: %v", err)
	}
	return nil
}

// clearDefaultRoutes deletes every default route for the given family on each
// listed interface (IPv4/IPv6 share one default-route table per family).
func clearDefaultRoutes(family string, ifaces []string) {
	for _, iface := range ifaces {
		if iface == "" {
			continue
		}
		for i := 0; i < 16; i++ {
			if _, err := runCmd("ip", family, "route", "del", "default", "dev", iface); err != nil {
				break
			}
		}
	}
}

// setDefaultGateway installs gw as the default route on iface. clearIfaces is
// non-nil for a host-wide gateway change (no -iface): in that case every
// default route on those interfaces is removed first so only one effective
// default remains. onlink lets the route be installed even while the link is
// being reconfigured by a network manager.
func setDefaultGateway(iface, gw string, clearIfaces []string) error {
	if !commandExists("ip") {
		return fmt.Errorf("未找到 ip 命令，无法设置网关")
	}
	ip := net.ParseIP(gw)
	if ip == nil {
		return fmt.Errorf("无效的网关地址: %s", gw)
	}
	family := "-4"
	if ip.To4() == nil {
		family = "-6"
	}

	if clearIfaces != nil {
		clearDefaultRoutes(family, clearIfaces)
	} else if iface != "" {
		clearDefaultRoutes(family, []string{iface})
	} else {
		for i := 0; i < 16; i++ {
			if _, err := runCmd("ip", family, "route", "del", "default"); err != nil {
				break
			}
		}
	}

	args := []string{family, "route", "replace", "default", "via", gw}
	if iface != "" {
		args = append(args, "dev", iface)
	}
	args = append(args, "onlink")
	if _, err := runCmd("ip", args...); err != nil {
		return fmt.Errorf("设置默认网关失败: %v", err)
	}
	return nil
}

// ifaceHasFamily reports whether name has an address of the requested family.
func ifaceHasFamily(name string, v4 bool) bool {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		if (ip.To4() != nil) == v4 {
			return true
		}
	}
	return false
}

// selectGatewayInterface picks the single interface that should own gw when
// -iface was omitted. It prefers the most specific subnet match (an interface
// directly connected to the gateway), then the current default-route interface,
// then the first interface with an address of the same family.
func selectGatewayInterface(gw string, candidates []string, preferred string) string {
	ip := net.ParseIP(gw)
	if ip == nil {
		return ""
	}
	isV4 := ip.To4() != nil
	best := ""
	bestBits := -1
	for _, name := range candidates {
		ifi, err := net.InterfaceByName(name)
		if err != nil {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP == nil {
				continue
			}
			if (ipnet.IP.To4() != nil) != isV4 || !ipnet.Contains(ip) {
				continue
			}
			ones, _ := ipnet.Mask.Size()
			if ones > bestBits || (ones == bestBits && name == preferred) {
				best = name
				bestBits = ones
			}
		}
	}
	if best != "" {
		return best
	}
	if preferred != "" && ifaceHasFamily(preferred, isV4) {
		return preferred
	}
	for _, name := range candidates {
		if ifaceHasFamily(name, isV4) {
			return name
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Network management backend detection
//
// A Linux host can run several network managers at once (for example
// NetworkManager for desktop links while systemd-resolved is active, or
// systemd-networkd for some links and NetworkManager for others). Applying a
// setting to "whatever process is running" is therefore not enough: we must
// pick the component that actually owns the link. The order below follows the
// owner of the link, not the resolver that happens to be running.
// ---------------------------------------------------------------------------

type netBackend int

const (
	backendUnknown netBackend = iota
	backendAndroid
	backendOpenWrt
	backendNetworkd
	backendNetworkManager
	backendResolved
	backendResolvConf
)

// detectBackend returns the network management backend that owns iface.
// When iface is empty (global DNS target) the function skips per-link managers.
func detectBackend(iface string) netBackend {
	if isAndroid() {
		return backendAndroid
	}
	if isOpenWrt() && commandExists("uci") {
		return backendOpenWrt
	}
	if iface != "" {
		if systemdNetworkdActive() && commandExists("networkctl") && networkdNetworkFile(iface) != "" {
			return backendNetworkd
		}
		if networkManagerActive() && commandExists("nmcli") && nmConnectionForIface(iface) != "" {
			return backendNetworkManager
		}
	}
	if systemctlIsActive("systemd-resolved") == "active" && commandExists("resolvectl") {
		return backendResolved
	}
	return backendResolvConf
}

// stateFilePath stores the NetworkManager connection that ipconfig changed so
// that -dhcp only reverts settings this tool actually wrote.
func stateFilePath(kind, iface string) string {
	name := strings.NewReplacer("/", "_", " ", "_", ":", "_").Replace(iface)
	return filepath.Join("/var/lib/ipconfig", kind+"-"+name)
}

// writeState stores one field per line so values containing spaces (such as a
// NetworkManager connection name) survive a round trip.
func writeState(kind, iface string, fields []string) {
	path := stateFilePath(kind, iface)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(strings.Join(uniq(fields), "\n")+"\n"), 0644)
}

func readState(kind, iface string) []string {
	b, err := os.ReadFile(stateFilePath(kind, iface))
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func clearState(kind, iface string) {
	_ = os.Remove(stateFilePath(kind, iface))
}

func splitDNSByFamily(dns []string) (v4, v6 []string) {
	for _, d := range dns {
		ip := net.ParseIP(d)
		if ip == nil {
			continue
		}
		if ip.To4() != nil {
			v4 = append(v4, d)
		} else {
			v6 = append(v6, d)
		}
	}
	return v4, v6
}

// legacyNetplanOverride is the file written by early ipconfig prototypes. It
// duplicates gateway/DNS in netplan, so it must be migrated away from before
// the systemd-networkd drop-in path can produce a single clean default route.
const legacyNetplanOverride = "/etc/netplan/99-lan-gateway.yaml"

// migrateLegacyNetplanOverride removes the known legacy file only when its
// content matches the old ipconfig signature. The original file is kept as a
// backup so nothing is lost if the heuristic is ever wrong.
func migrateLegacyNetplanOverride() (bool, string) {
	b, err := os.ReadFile(legacyNetplanOverride)
	if err != nil {
		return false, ""
	}
	content := string(b)
	for _, marker := range []string{
		"dhcp4-overrides:",
		"use-routes: false",
		"use-dns: false",
		"routes:",
		"nameservers:",
	} {
		if !strings.Contains(content, marker) {
			return false, ""
		}
	}
	backup := legacyNetplanOverride + ".ipconfig.bak"
	if _, err := os.Stat(backup); err != nil {
		if err := os.WriteFile(backup, b, 0600); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 备份旧版 netplan 配置失败: %v\n", err)
			return false, backup
		}
	}
	if err := os.Remove(legacyNetplanOverride); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 移除旧版 netplan 配置失败: %v\n", err)
		return false, backup
	}
	if commandExists("netplan") {
		if _, err := runCmd("netplan", "generate"); err != nil {
			// Put the file back so a failed migration never leaves the host
			// with less configuration than before.
			_ = os.WriteFile(legacyNetplanOverride, b, 0600)
			fmt.Fprintf(os.Stderr, "警告: netplan generate 失败，已恢复旧版配置: %v\n", err)
			return false, backup
		}
	}
	return true, backup
}

// ---------------------------------------------------------------------------
// systemd-networkd persistent overrides
//
// resolvectl only changes systemd-resolved's runtime state. On a host where
// systemd-networkd manages the link, the DHCP client / IPv6 RA client will
// re-push the DHCP/RA provided DNS (and default route) on the next lease or
// router advertisement, silently undoing the change. To make -dns / -gw stick
// we write a drop-in next to the .network file used for the link, disable the
// DHCP/RA supplied values there, and let networkd apply our static values.
// ---------------------------------------------------------------------------

const networkdDropInPrefix = "90-ipconfig"

func systemdNetworkdActive() bool {
	return systemctlIsActive("systemd-networkd") == "active"
}

// networkdNetworkFile returns the .network file systemd-networkd currently
// uses for the given interface, or "" when the link is not managed by networkd.
func networkdNetworkFile(iface string) string {
	if iface == "" || !commandExists("networkctl") {
		return ""
	}
	out, err := runCmd("networkctl", "--no-pager", "--no-legend", "status", iface)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Network File:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "Network File:"))
			if v != "" && v != "n/a" {
				return v
			}
		}
	}
	return ""
}

// networkdDropInDir returns the drop-in directory for the .network file that
// networkd uses for iface. Drop-in files in /etc apply to a main file located
// in /run or /usr/lib as well, which is exactly what netplan-generated files
// need.
func networkdDropInDir(iface string) string {
	base := networkdNetworkFile(iface)
	if base == "" {
		return ""
	}
	return filepath.Join("/etc/systemd/network", filepath.Base(base)+".d")
}

func networkdDropInPath(iface, kind string) string {
	dir := networkdDropInDir(iface)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, networkdDropInPrefix+"-"+kind+".conf")
}

func networkdOverrideExists(iface, kind string) bool {
	path := networkdDropInPath(iface, kind)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func writeNetworkdDropIn(iface, kind, content string) error {
	path := networkdDropInPath(iface, kind)
	if path == "" {
		return fmt.Errorf("网卡 %s 不由 systemd-networkd 管理", iface)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0644)
}

func networkdDNSDropIn(dns []string) string {
	var b strings.Builder
	b.WriteString("# Generated by ipconfig. DHCP/RA must not override these DNS servers.\n")
	b.WriteString("[Network]\n")
	// Clear DNS servers inherited from the main .network file first, so the
	// explicit list below is the only statically configured set.
	b.WriteString("DNS=\n")
	for _, d := range dns {
		b.WriteString("DNS=" + d + "\n")
	}
	b.WriteString("\n[DHCPv4]\nUseDNS=false\n")
	b.WriteString("\n[DHCPv6]\nUseDNS=false\n")
	b.WriteString("\n[IPv6AcceptRA]\nUseDNS=false\n")
	return b.String()
}

func networkdGatewayDropIn(gw string) string {
	ip := net.ParseIP(gw)
	isV4 := ip != nil && ip.To4() != nil
	dest := "0.0.0.0/0"
	if !isV4 {
		dest = "::/0"
	}
	var b strings.Builder
	b.WriteString("# Generated by ipconfig. DHCP/RA must not override this default route.\n")
	if isV4 {
		// Only suppress IPv4 routes; leave IPv6 RA/DHCPv6 routing untouched.
		b.WriteString("[DHCPv4]\nUseRoutes=false\n")
	} else {
		// Only suppress the IPv6 RA default gateway; keep prefix routes and
		// IPv4 DHCP routing untouched.
		b.WriteString("[IPv6AcceptRA]\nUseGateway=false\n")
	}
	b.WriteString("\n[Route]\n")
	b.WriteString("Destination=" + dest + "\n")
	b.WriteString("Gateway=" + gw + "\n")
	b.WriteString("GatewayOnLink=true\n")
	// No Metric= on purpose: the kernel default (0) keeps this route ahead of
	// DHCP/RA defaults and any leftover static route with a positive metric.
	return b.String()
}

// networkdNoRouteDropIn suppresses only the DHCP/RA supplied default route on
// an interface that must not own the host default gateway.
func networkdNoRouteDropIn(gw string) string {
	ip := net.ParseIP(gw)
	isV4 := ip != nil && ip.To4() != nil
	var b strings.Builder
	b.WriteString("# Generated by ipconfig. Suppress the DHCP/RA default route so the\n")
	b.WriteString("# configured default gateway stays the only effective default.\n")
	if isV4 {
		b.WriteString("[DHCPv4]\nUseRoutes=false\n")
	} else {
		b.WriteString("[IPv6AcceptRA]\nUseGateway=false\n")
	}
	return b.String()
}

// waitNetworkdSettled waits until networkd reports the requested gateway/DNS
// for all targets, or the timeout expires. networkctl reconfigure is
// asynchronous, so runtime route changes must not race with it.
func waitNetworkdSettled(ifaces []string, gw string, dns []string) {
	if len(ifaces) == 0 || !commandExists("networkctl") {
		return
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		ok := true
		for _, iface := range ifaces {
			out, err := runCmd("networkctl", "--no-pager", "status", iface)
			if err != nil {
				ok = false
				break
			}
			if gw != "" && !networkctlFieldContains(out, "Gateway:", gw) {
				ok = false
				break
			}
			for _, d := range dns {
				if !networkctlFieldContains(out, "DNS:", d) {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
		}
		if ok || time.Now().After(deadline) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func networkctlFieldContains(out, key, value string) bool {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key) && strings.Contains(line, value) {
			return true
		}
	}
	return false
}

// pruneNetworkdDropIns removes ipconfig drop-ins of the given kinds that are
// not in keep. This clears gateway/route suppression written for an interface
// that is no longer the selected gateway owner.
func pruneNetworkdDropIns(kinds []string, keep map[string]bool) bool {
	changed := false
	for _, kind := range kinds {
		matches, _ := filepath.Glob("/etc/systemd/network/*.d/" + networkdDropInPrefix + "-" + kind + ".conf")
		for _, path := range matches {
			if keep[path] {
				continue
			}
			if err := os.Remove(path); err == nil {
				changed = true
			}
		}
	}
	return changed
}

// persistNetworkdSettings writes persistent DNS/gateway overrides for the
// interfaces managed by systemd-networkd, suppresses default routes on the
// non-owning interfaces, and asks networkd to apply everything. It is best
// effort: failures are reported as warnings so that the runtime path can still
// be attempted.
func persistNetworkdSettings(gwIfaces, dnsIfaces []string, gw string, dns []string, suppressIfaces []string) []string {
	if !systemdNetworkdActive() || !commandExists("networkctl") {
		return nil
	}
	if gw == "" && len(dns) == 0 {
		return nil
	}
	if pidof("dhcpcd") {
		fmt.Fprintln(os.Stderr, "警告: 检测到 dhcpcd 正在运行，它可能通过 resolvconf 覆盖 DNS；建议先停止该进程（例如 sudo dhcpcd -x <iface>）")
	}

	changedSet := map[string]bool{}
	var changed []string
	markChanged := func(iface string) {
		if !changedSet[iface] {
			changedSet[iface] = true
			changed = append(changed, iface)
		}
	}

	keep := map[string]bool{}
	for _, iface := range gwIfaces {
		if path := networkdDropInPath(iface, "gw"); path != "" {
			keep[path] = true
		}
	}
	for _, iface := range suppressIfaces {
		if path := networkdDropInPath(iface, "noroute"); path != "" {
			keep[path] = true
		}
	}

	for _, iface := range dnsIfaces {
		if networkdNetworkFile(iface) == "" {
			continue
		}
		if len(dns) > 0 {
			if err := writeNetworkdDropIn(iface, "dns", networkdDNSDropIn(dns)); err != nil {
				fmt.Fprintf(os.Stderr, "警告: 写入网卡 %s 的 DNS 持久配置失败: %v\n", iface, err)
			} else {
				markChanged(iface)
			}
		}
	}
	for _, iface := range gwIfaces {
		if networkdNetworkFile(iface) == "" {
			continue
		}
		if gw == "" {
			continue
		}
		if err := writeNetworkdDropIn(iface, "gw", networkdGatewayDropIn(gw)); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 写入网卡 %s 的网关持久配置失败: %v\n", iface, err)
		} else {
			markChanged(iface)
		}
	}
	for _, iface := range suppressIfaces {
		if networkdNetworkFile(iface) == "" {
			continue
		}
		if err := writeNetworkdDropIn(iface, "noroute", networkdNoRouteDropIn(gw)); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 写入网卡 %s 的默认路由抑制配置失败: %v\n", iface, err)
		} else {
			markChanged(iface)
		}
	}
	if gw != "" && pruneNetworkdDropIns([]string{"gw", "noroute"}, keep) {
		// Removed files need a reload; the removed interface is already cleared
		// at runtime by setDefaultGateway().
		changedSet[""] = true
	}

	if len(changed) == 0 && !changedSet[""] {
		return nil
	}
	if _, err := runCmd("networkctl", "reload"); err != nil {
		fmt.Fprintf(os.Stderr, "警告: systemd-networkd reload 失败: %v\n", err)
		return changed
	}
	for _, iface := range changed {
		if _, err := runCmd("networkctl", "reconfigure", iface); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 重新配置网卡 %s 失败: %v\n", iface, err)
		}
	}
	waitNetworkdSettled(gwIfaces, gw, dns)
	return changed
}

// persistOutcome records which persistent settings ipconfig applied per link.
type persistOutcome struct {
	dns bool
	gw  bool
}

// persistOverrides writes DNS/gateway settings through the component that owns
// each link. Gateway and DNS may target different interface sets: a host-wide
// default gateway has exactly one owner, while DNS is applied to every usable
// link. All persistent work happens before setInterfaceIP(): reactivating a
// managed link can reset addresses, so the runtime IP must be applied last.
func persistOverrides(gwIfaces, dnsIfaces []string, gw string, dns []string, globalGateway bool) map[string]persistOutcome {
	out := map[string]persistOutcome{}
	if gw == "" && len(dns) == 0 {
		return out
	}
	gwSet := map[string]bool{}
	for _, iface := range gwIfaces {
		if gw != "" {
			gwSet[iface] = true
		}
	}
	dnsSet := map[string]bool{}
	for _, iface := range dnsIfaces {
		if len(dns) > 0 {
			dnsSet[iface] = true
		}
	}
	all := append(append([]string{}, gwIfaces...), dnsIfaces...)

	var networkdGW, networkdDNS []string
	for _, iface := range uniq(all) {
		if iface == "" {
			continue
		}
		if gwSet[iface] {
			networkdGW = append(networkdGW, iface)
		}
		if dnsSet[iface] {
			networkdDNS = append(networkdDNS, iface)
		}
		oc := persistOutcome{dns: dnsSet[iface], gw: gwSet[iface]}
		g, d := "", []string(nil)
		if gwSet[iface] {
			g = gw
		}
		if dnsSet[iface] {
			d = dns
		}
		switch detectBackend(iface) {
		case backendNetworkd:
			// handled together below
		case backendNetworkManager:
			got, err := persistNetworkManagerSettings(iface, g, d)
			out[iface] = mergePersistOutcome(out[iface], got, oc)
			if err != nil {
				fmt.Fprintf(os.Stderr, "警告: 写入网卡 %s 的 NetworkManager 持久配置失败: %v\n", iface, err)
			}
		case backendOpenWrt:
			got, err := persistOpenWrtSettings(iface, g, d)
			out[iface] = mergePersistOutcome(out[iface], got, oc)
			if err != nil {
				fmt.Fprintf(os.Stderr, "警告: 写入网卡 %s 的 OpenWrt 持久配置失败: %v\n", iface, err)
			}
		}
	}

	// When the gateway was selected host-wide, suppress DHCP/RA default routes
	// on the other links so the chosen gateway stays the only default.
	var suppress []string
	if globalGateway && len(gwIfaces) == 1 && gw != "" {
		for _, iface := range configurableInterfaces() {
			if gwSet[iface] {
				continue
			}
			switch detectBackend(iface) {
			case backendNetworkd:
				suppress = append(suppress, iface)
			case backendNetworkManager:
				if commandExists("nmcli") {
					resetNetworkManagerGateway(iface)
				}
			case backendOpenWrt:
				if isOpenWrt() && commandExists("uci") {
					resetOpenWrtGateway(iface)
				}
			}
		}
	}

	if len(networkdGW) > 0 || len(networkdDNS) > 0 || len(suppress) > 0 {
		for _, iface := range persistNetworkdSettings(networkdGW, networkdDNS, gw, dns, suppress) {
			if !gwSet[iface] && !dnsSet[iface] {
				continue
			}
			out[iface] = mergePersistOutcome(out[iface], persistOutcome{dns: dnsSet[iface], gw: gwSet[iface]}, persistOutcome{})
		}
	}
	return out
}

func mergePersistOutcome(dst, got, want persistOutcome) persistOutcome {
	return persistOutcome{
		dns: dst.dns || got.dns || want.dns,
		gw:  dst.gw || got.gw || want.gw,
	}
}

// removeOverrides clears persistent settings written by ipconfig so that DHCP
// supplied values can take over again. It also removes stale systemd-networkd
// drop-ins even when networkd is not running, which would otherwise come back
// the next time the service starts.
func removeOverrides(ifaces []string, sweep bool) []string {
	var changed []string
	if removeNetworkdOverrides(ifaces, sweep) {
		changed = append(changed, "systemd-networkd")
	}
	// Reset by recorded state/markers instead of the currently detected
	// backend: a link may have been reconfigured by DHCP or changed manager
	// since ipconfig wrote the override.
	if commandExists("nmcli") {
		for _, iface := range ifaces {
			if resetNetworkManagerSettings(iface) {
				changed = append(changed, "NetworkManager("+iface+")")
			}
		}
	}
	if isOpenWrt() && commandExists("uci") {
		for _, iface := range ifaces {
			if resetOpenWrtSettings(iface) {
				changed = append(changed, "OpenWrt("+iface+")")
			}
		}
	}
	return uniq(changed)
}

// removeNetworkdOverrides deletes the drop-ins written by ipconfig. With
// sweep=true it removes every 90-ipconfig-*.conf under /etc/systemd/network,
// which also catches stale files left by a previous interface name.
func removeNetworkdOverrides(ifaces []string, sweep bool) bool {
	if !fileExists("/etc/systemd/network") && !commandExists("networkctl") {
		return false
	}
	changed := false
	dirs := map[string]bool{}
	remove := func(path string) {
		if path == "" {
			return
		}
		if err := os.Remove(path); err == nil {
			changed = true
			dirs[filepath.Dir(path)] = true
		} else if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "警告: 删除持久配置 %s 失败: %v\n", path, err)
		}
	}
	for _, iface := range ifaces {
		for _, kind := range []string{"dns", "gw", "noroute"} {
			remove(networkdDropInPath(iface, kind))
		}
	}
	if sweep {
		matches, _ := filepath.Glob("/etc/systemd/network/*.d/" + networkdDropInPrefix + "-*.conf")
		for _, p := range matches {
			remove(p)
		}
	} else {
		// networkctl may not report a Network File while networkd is stopped,
		// so also match the drop-in directory by interface name.
		for _, iface := range ifaces {
			matches, _ := filepath.Glob("/etc/systemd/network/*" + iface + ".network.d/" + networkdDropInPrefix + "-*.conf")
			for _, p := range matches {
				remove(p)
			}
		}
	}
	for d := range dirs {
		_ = os.Remove(d) // only removes the directory when empty
	}
	if changed && systemdNetworkdActive() && commandExists("networkctl") {
		if _, err := runCmd("networkctl", "reload"); err != nil {
			fmt.Fprintf(os.Stderr, "警告: systemd-networkd reload 失败: %v\n", err)
		}
	}
	return changed
}

// persistNetworkManagerSettings writes DNS/gateway into the NetworkManager
// connection profile, disables DHCP/RA supplied values for those families and
// reactivates the connection once. The connection name is recorded so -dhcp
// only resets profiles that this tool modified.
func persistNetworkManagerSettings(iface, gw string, dns []string) (persistOutcome, error) {
	con := nmConnectionForIface(iface)
	if con == "" {
		return persistOutcome{}, fmt.Errorf("无法确定网卡 %s 对应的 NetworkManager 连接", iface)
	}
	var fields []string
	var errs []string
	if len(dns) > 0 {
		v4, v6 := splitDNSByFamily(dns)
		if len(v4) > 0 {
			if _, err := runCmd("nmcli", "connection", "modify", con, "ipv4.dns", strings.Join(v4, ","), "ipv4.ignore-auto-dns", "yes"); err != nil {
				errs = append(errs, fmt.Sprintf("IPv4 DNS: %v", err))
			} else {
				fields = append(fields, "dns4")
			}
		}
		if len(v6) > 0 {
			if _, err := runCmd("nmcli", "connection", "modify", con, "ipv6.dns", strings.Join(v6, ","), "ipv6.ignore-auto-dns", "yes"); err != nil {
				errs = append(errs, fmt.Sprintf("IPv6 DNS: %v", err))
			} else {
				fields = append(fields, "dns6")
			}
		}
	}
	if gw != "" {
		ip := net.ParseIP(gw)
		if ip == nil {
			return persistOutcome{}, fmt.Errorf("无效的网关地址: %s", gw)
		}
		if ip.To4() != nil {
			if _, err := runCmd("nmcli", "connection", "modify", con, "ipv4.gateway", gw, "ipv4.ignore-auto-routes", "yes"); err != nil {
				errs = append(errs, fmt.Sprintf("IPv4 网关: %v", err))
			} else {
				fields = append(fields, "gw4")
			}
		} else {
			if _, err := runCmd("nmcli", "connection", "modify", con, "ipv6.gateway", gw, "ipv6.ignore-auto-routes", "yes"); err != nil {
				errs = append(errs, fmt.Sprintf("IPv6 网关: %v", err))
			} else {
				fields = append(fields, "gw6")
			}
		}
	}
	if len(fields) > 0 {
		mergeNMState(iface, con, fields)
	}
	oc := persistOutcome{}
	for _, f := range fields {
		switch f {
		case "dns4", "dns6":
			oc.dns = true
		case "gw4", "gw6":
			oc.gw = true
		}
	}
	if len(errs) > 0 {
		return oc, fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	if len(fields) == 0 {
		return oc, nil
	}
	if _, err := runCmd("nmcli", "connection", "up", con); err != nil {
		return oc, fmt.Errorf("重新激活连接 %s 失败: %v", con, err)
	}
	return oc, nil
}

// mergeNMState records the connection and every field ipconfig has changed,
// preserving fields recorded by earlier runs so -dhcp can revert them all.
func mergeNMState(iface, con string, fields []string) {
	seen := map[string]bool{}
	merged := []string{"con=" + con}
	for _, f := range append(readState("nm", iface), fields...) {
		if f == "" || strings.HasPrefix(f, "con=") || seen[f] {
			continue
		}
		seen[f] = true
		merged = append(merged, f)
	}
	writeState("nm", iface, merged)
}

// resetNetworkManagerSettings switches a profile touched by ipconfig back to
// DHCP and removes the static DNS/gateway values it installed.
func resetNetworkManagerSettings(iface string) bool {
	fields := readState("nm", iface)
	if len(fields) == 0 {
		return false
	}
	con := ""
	have := map[string]bool{}
	for _, f := range fields {
		if strings.HasPrefix(f, "con=") {
			con = strings.TrimPrefix(f, "con=")
			continue
		}
		have[f] = true
	}
	if con == "" {
		con = nmConnectionForIface(iface)
	}
	if con == "" {
		clearState("nm", iface)
		return false
	}
	args := []string{"connection", "modify", con, "ipv4.method", "auto", "ipv4.addresses", ""}
	if have["dns4"] {
		args = append(args, "ipv4.dns", "", "ipv4.ignore-auto-dns", "no")
	}
	if have["gw4"] {
		args = append(args, "ipv4.gateway", "", "ipv4.ignore-auto-routes", "no")
	}
	if have["dns6"] {
		args = append(args, "ipv6.dns", "", "ipv6.ignore-auto-dns", "no")
	}
	if have["gw6"] {
		args = append(args, "ipv6.gateway", "", "ipv6.ignore-auto-routes", "no")
	}
	if _, err := runCmd("nmcli", args...); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 恢复 NetworkManager 连接 %s 失败: %v\n", con, err)
		return false
	}
	_, _ = runCmd("nmcli", "connection", "up", con)
	clearState("nm", iface)
	return true
}

// resetNetworkManagerGateway reverts only the gateway fields written by
// ipconfig. It is used when the host-wide default gateway moves to another
// interface: the old link keeps its DNS override but must not keep a static
// default route.
func resetNetworkManagerGateway(iface string) bool {
	fields := readState("nm", iface)
	if len(fields) == 0 {
		return false
	}
	con := ""
	have := map[string]bool{}
	for _, f := range fields {
		if strings.HasPrefix(f, "con=") {
			con = strings.TrimPrefix(f, "con=")
			continue
		}
		have[f] = true
	}
	if con == "" {
		con = nmConnectionForIface(iface)
	}
	if con == "" {
		return false
	}
	var args []string
	if have["gw4"] {
		args = append(args, "ipv4.gateway", "", "ipv4.ignore-auto-routes", "no")
	}
	if have["gw6"] {
		args = append(args, "ipv6.gateway", "", "ipv6.ignore-auto-routes", "no")
	}
	if len(args) == 0 {
		return false
	}
	base := []string{"connection", "modify", con}
	if _, err := runCmd("nmcli", append(base, args...)...); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 恢复 NetworkManager 连接 %s 的网关失败: %v\n", con, err)
		return false
	}
	_, _ = runCmd("nmcli", "connection", "up", con)
	remain := []string{"con=" + con}
	for _, f := range fields {
		if strings.HasPrefix(f, "con=") || f == "gw4" || f == "gw6" {
			continue
		}
		remain = append(remain, f)
	}
	if len(remain) == 1 {
		clearState("nm", iface)
	} else {
		writeState("nm", iface, remain)
	}
	return true
}

// persistOpenWrtSettings saves DNS and gateway into UCI. The gateway is stored
// as an explicit default route and the interface's DHCP default route is
// suppressed, matching the documented netifd way of overriding a lease.
func persistOpenWrtSettings(iface, gw string, dns []string) (persistOutcome, error) {
	sec := findUCINetworkSection(iface)
	if sec == "" {
		return persistOutcome{}, fmt.Errorf("无法在 /etc/config/network 中找到与网卡 %s 对应的接口段", iface)
	}
	oc := persistOutcome{}
	if len(dns) > 0 {
		if err := setDNSOpenWrt(iface, dns); err != nil {
			return oc, err
		}
		oc.dns = true
	}
	if gw != "" {
		if err := setGatewayOpenWrt(iface, gw); err != nil {
			return oc, err
		}
		oc.gw = true
	}
	return oc, nil
}

// resetOpenWrtSettings reverts the UCI changes made by ipconfig for -dhcp,
// restoring any values that were present before ipconfig wrote its overrides.
func resetOpenWrtSettings(iface string) bool {
	sec := findUCINetworkSection(iface)
	if sec == "" {
		return false
	}
	_, hasDNS := uciGet(sec, "ipconfig_dns")
	_, hasGW := uciGet(sec, "ipconfig_gw")
	if !hasDNS && !hasGW {
		return false
	}
	if hasDNS {
		uciRestoreList(sec, "dns")
		uciRestore(sec, "peerdns")
		_, _ = runCmd("uci", "-q", "delete", "network."+sec+".ipconfig_dns")
	}
	if hasGW {
		openWrtRestoreGateway(sec)
	}
	if _, err := runCmd("uci", "commit", "network"); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 提交 OpenWrt 网络配置失败: %v\n", err)
		return false
	}
	_ = reloadOpenWrtNetwork()
	return true
}

// openWrtRestoreGateway restores the UCI gateway-related options recorded by
// setGatewayOpenWrt, without touching DNS overrides.
func openWrtRestoreGateway(sec string) {
	proto := openWrtInterfaceProto(sec)
	if proto == "" || proto == "static" || proto == "none" {
		uciRestore(sec, "gateway")
		uciRestore(sec, "ip6gw")
	} else {
		_, _ = runCmd("uci", "-q", "delete", "network.ipconfig_gw4")
		_, _ = runCmd("uci", "-q", "delete", "network.ipconfig_gw6")
		uciRestore(sec, "defaultroute")
	}
	_, _ = runCmd("uci", "-q", "delete", "network."+sec+".ipconfig_gw")
}

// resetOpenWrtGateway reverts only the gateway override for a link that no
// longer owns the host-wide default gateway.
func resetOpenWrtGateway(iface string) bool {
	sec := findUCINetworkSection(iface)
	if sec == "" {
		return false
	}
	if _, hasGW := uciGet(sec, "ipconfig_gw"); !hasGW {
		return false
	}
	openWrtRestoreGateway(sec)
	if _, err := runCmd("uci", "commit", "network"); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 提交 OpenWrt 网络配置失败: %v\n", err)
		return false
	}
	_ = reloadOpenWrtNetwork()
	return true
}

// dnsApplyTargets returns the interfaces that DNS should be applied to.
// When the system has no per-interface DNS backend, a single global target
// ("") is enough because /etc/resolv.conf is shared by all interfaces.
func dnsApplyTargets(ifaces []string) []string {
	if perInterfaceDNS() {
		return ifaces
	}
	return []string{""}
}

// perInterfaceDNS reports whether DNS is managed per interface on this system.
func perInterfaceDNS() bool {
	if isAndroid() {
		return false
	}
	if systemctlIsActive("systemd-resolved") == "active" && commandExists("resolvectl") {
		return true
	}
	if isOpenWrt() && commandExists("uci") {
		return true
	}
	if networkManagerActive() && commandExists("nmcli") {
		return true
	}
	return false
}

// setDNSServers applies DNS through the component that owns iface. persisted
// reports whether persistOverrides() already saved the value, in which case
// the persistent write is skipped to avoid duplicate UCI list entries or a
// needless NetworkManager reactivation. Runtime state is still refreshed for
// systemd-resolved so the new resolver takes effect immediately.
func setDNSServers(iface string, dns []string, persisted bool) (string, error) {
	if isAndroid() {
		return "", fmt.Errorf("Android 的 DNS 由系统 netd/系统设置管理，命令行无法可靠修改；请通过系统设置修改 DNS")
	}
	switch detectBackend(iface) {
	case backendOpenWrt:
		if persisted {
			return "OpenWrt UCI (已持久化到 /etc/config/network)", nil
		}
		if err := setDNSOpenWrt(iface, dns); err != nil {
			return "", err
		}
		return "OpenWrt UCI (已保存并重载网络)", nil
	case backendNetworkManager:
		if persisted {
			return "NetworkManager (nmcli，已持久化到连接配置)", nil
		}
		if err := setDNSNetworkManager(iface, dns); err != nil {
			return "", err
		}
		return "NetworkManager (nmcli)", nil
	case backendNetworkd, backendResolved:
		args := []string{"dns"}
		if iface != "" {
			args = append(args, iface)
		}
		args = append(args, dns...)
		if _, err := runCmd("resolvectl", args...); err != nil {
			return "", fmt.Errorf("通过 systemd-resolved 设置 DNS 失败: %v", err)
		}
		_, _ = runCmd("resolvectl", "flush-caches")
		if persisted || networkdOverrideExists(iface, "dns") {
			return "systemd-resolved (resolvectl) + systemd-networkd drop-in（已持久化，DHCP/RA 不再覆盖）", nil
		}
		return "systemd-resolved (resolvectl，运行时生效，重启后可能恢复)", nil
	default:
		if err := writeResolvConf(dns); err != nil {
			return "", err
		}
		return "/etc/resolv.conf (已备份为 .ipconfig.bak)", nil
	}
}

func isAndroid() bool {
	if commandExists("getprop") && strings.TrimSpace(getprop("ro.build.version.release")) != "" {
		return true
	}
	_, err := os.Stat("/system/build.prop")
	return err == nil
}

func isOpenWrt() bool {
	return fileExists("/etc/openwrt_release")
}

func networkManagerActive() bool {
	return systemctlIsActive("NetworkManager") == "active"
}

// preflightDNS checks whether DNS can be applied on this system before any
// other change (IP/gateway) is made, so a failure does not leave partial config.
func preflightDNS(iface string) error {
	if isAndroid() {
		return fmt.Errorf("Android 的 DNS 由系统 netd/系统设置管理，命令行无法可靠修改；请通过系统设置修改 DNS")
	}
	switch detectBackend(iface) {
	case backendOpenWrt:
		if findUCINetworkSection(iface) == "" {
			return fmt.Errorf("无法在 /etc/config/network 中找到与网卡 %s 对应的接口段；请用 -iface 指定 OpenWrt 接口名（例如 lan 或 wan）", iface)
		}
	case backendNetworkManager:
		if nmConnectionForIface(iface) == "" {
			return fmt.Errorf("无法确定网卡 %s 对应的 NetworkManager 连接", iface)
		}
	}
	return nil
}

func setDNSOpenWrt(iface string, dns []string) error {
	sec := findUCINetworkSection(iface)
	if sec == "" {
		return fmt.Errorf("无法在 /etc/config/network 中找到与网卡 %s 对应的接口段；请用 -iface 指定 OpenWrt 接口名（例如 lan 或 wan）", iface)
	}
	uciRemember(sec, "peerdns")
	uciRememberList(sec, "dns")
	if _, err := runCmd("uci", "set", "network."+sec+".peerdns=0"); err != nil {
		return fmt.Errorf("设置 OpenWrt peerdns 失败: %v", err)
	}
	_, _ = runCmd("uci", "-q", "delete", "network."+sec+".dns")
	for _, d := range dns {
		if _, err := runCmd("uci", "add_list", "network."+sec+".dns="+d); err != nil {
			return fmt.Errorf("设置 OpenWrt DNS 失败: %v", err)
		}
	}
	if _, err := runCmd("uci", "set", "network."+sec+".ipconfig_dns=1"); err != nil {
		return fmt.Errorf("标记 OpenWrt DNS 覆盖失败: %v", err)
	}
	if _, err := runCmd("uci", "commit", "network"); err != nil {
		return fmt.Errorf("提交 OpenWrt 网络配置失败: %v", err)
	}
	return reloadOpenWrtNetwork()
}

// uciGet returns an option value and whether it is set.
func uciGet(sec, opt string) (string, bool) {
	out, err := runCmd("uci", "-q", "get", "network."+sec+"."+opt)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}

// uciRemember saves the previous value of opt once, so -dhcp can restore it.
// The sentinel __unset__ records that the option did not exist before ipconfig.
func uciRemember(sec, opt string) {
	if _, ok := uciGet(sec, "ipconfig_prev_"+opt); ok {
		return
	}
	prev := "__unset__"
	if v, ok := uciGet(sec, opt); ok {
		prev = v
	}
	_, _ = runCmd("uci", "set", "network."+sec+".ipconfig_prev_"+opt+"="+prev)
}

// uciRestore returns opt to the value recorded by uciRemember, deleting it when
// it did not exist before.
func uciRestore(sec, opt string) {
	prev, ok := uciGet(sec, "ipconfig_prev_"+opt)
	if ok {
		if prev == "__unset__" {
			_, _ = runCmd("uci", "-q", "delete", "network."+sec+"."+opt)
		} else {
			_, _ = runCmd("uci", "set", "network."+sec+"."+opt+"="+prev)
		}
	}
	_, _ = runCmd("uci", "-q", "delete", "network."+sec+".ipconfig_prev_"+opt)
}

// uciRememberList is uciRemember for list options such as dns, whose values
// must be restored with add_list rather than set.
func uciRememberList(sec, opt string) {
	if _, ok := uciGet(sec, "ipconfig_prev_"+opt); ok {
		return
	}
	prev := "__unset__"
	if v, ok := uciGet(sec, opt); ok {
		prev = v
	}
	_, _ = runCmd("uci", "set", "network."+sec+".ipconfig_prev_"+opt+"="+prev)
}

// uciRestoreList restores a list option recorded by uciRememberList.
func uciRestoreList(sec, opt string) {
	prev, ok := uciGet(sec, "ipconfig_prev_"+opt)
	if ok {
		_, _ = runCmd("uci", "-q", "delete", "network."+sec+"."+opt)
		if prev != "__unset__" {
			for _, v := range strings.Fields(prev) {
				_, _ = runCmd("uci", "add_list", "network."+sec+"."+opt+"="+v)
			}
		}
	}
	_, _ = runCmd("uci", "-q", "delete", "network."+sec+".ipconfig_prev_"+opt)
}

func openWrtInterfaceProto(sec string) string {
	out, err := runCmd("uci", "-q", "get", "network."+sec+".proto")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// setGatewayOpenWrt persists the default gateway in UCI. A static interface
// simply gets its gateway option replaced; a DHCP interface would otherwise
// reinstall the leased default route, so defaultroute is disabled and an
// explicit route/route6 section is added instead.
func setGatewayOpenWrt(iface, gw string) error {
	sec := findUCINetworkSection(iface)
	if sec == "" {
		return fmt.Errorf("无法在 /etc/config/network 中找到与网卡 %s 对应的接口段；请用 -iface 指定 OpenWrt 接口名（例如 lan 或 wan）", iface)
	}
	ip := net.ParseIP(gw)
	if ip == nil {
		return fmt.Errorf("无效的网关地址: %s", gw)
	}
	v4 := ip.To4() != nil
	proto := openWrtInterfaceProto(sec)
	if proto == "" || proto == "static" || proto == "none" {
		opt := "gateway"
		if !v4 {
			opt = "ip6gw"
		}
		uciRemember(sec, opt)
		if _, err := runCmd("uci", "set", "network."+sec+"."+opt+"="+gw); err != nil {
			return fmt.Errorf("设置 OpenWrt 网关失败: %v", err)
		}
	} else {
		uciRemember(sec, "defaultroute")
		if _, err := runCmd("uci", "set", "network."+sec+".defaultroute=0"); err != nil {
			return fmt.Errorf("设置 OpenWrt defaultroute 失败: %v", err)
		}
		name := "ipconfig_gw4"
		typ := "route"
		target := "0.0.0.0/0"
		if !v4 {
			name = "ipconfig_gw6"
			typ = "route6"
			target = "::/0"
		}
		steps := [][]string{
			{"set", "network." + name + "=" + typ},
			{"set", "network." + name + ".interface=" + sec},
			{"set", "network." + name + ".target=" + target},
			{"set", "network." + name + ".gateway=" + gw},
			{"set", "network." + name + ".metric=100"},
		}
		for _, step := range steps {
			if _, err := runCmd("uci", step...); err != nil {
				return fmt.Errorf("设置 OpenWrt 默认路由失败: %v", err)
			}
		}
	}
	if _, err := runCmd("uci", "set", "network."+sec+".ipconfig_gw=1"); err != nil {
		return fmt.Errorf("标记 OpenWrt 网关覆盖失败: %v", err)
	}
	if _, err := runCmd("uci", "commit", "network"); err != nil {
		return fmt.Errorf("提交 OpenWrt 网络配置失败: %v", err)
	}
	return reloadOpenWrtNetwork()
}

func reloadOpenWrtNetwork() error {
	if fileExists("/etc/init.d/network") {
		if _, err := runCmd("/etc/init.d/network", "reload"); err != nil {
			return fmt.Errorf("重载 OpenWrt 网络失败: %v", err)
		}
	}
	if fileExists("/etc/init.d/dnsmasq") {
		_, _ = runCmd("/etc/init.d/dnsmasq", "restart")
	}
	return nil
}

func applyDHCP(iface string) error {
	// If systemd-networkd already manages this link, let it perform DHCP.
	// Starting a second client (dhcpcd/dhclient) would fight over DNS/routes
	// and, in dhcpcd's case, leave a daemon running after ipconfig exits.
	if systemdNetworkdActive() && commandExists("networkctl") && networkdNetworkFile(iface) != "" {
		if _, err := runCmd("networkctl", "reconfigure", iface); err != nil {
			return fmt.Errorf("通过 systemd-networkd 重新获取 DHCP 失败: %v", err)
		}
		if waitForIPv4(iface, 15*time.Second) {
			return nil
		}
		return fmt.Errorf("systemd-networkd 重新配置后未在超时时间内获得 IPv4 地址")
	}
	// Try common DHCP clients.
	if isOpenWrt() && commandExists("udhcpc") {
		// BusyBox udhcpc
		_, err := runCmd("udhcpc", "-i", iface, "-n", "-q", "-t", "5", "-T", "2")
		if err == nil {
			return nil
		}
	}
	if commandExists("dhclient") {
		_, _ = runCmd("ip", "addr", "flush", "dev", iface, "scope", "global")
		// -1 makes dhclient attempt exactly once and exit instead of
		// leaving a background daemon behind.
		_, err := runCmd("dhclient", "-1", "-v", iface)
		if err == nil {
			return nil
		}
	}
	if commandExists("dhcpcd") {
		if pidof("dhcpcd") {
			// A daemon already exists; just ask it to rebind.
			if _, err := runCmd("dhcpcd", "-n", iface); err == nil {
				return nil
			}
		} else {
			// Start dhcpcd, wait for a lease, then stop it without releasing
			// the lease or removing the configuration it applied.
			if _, err := runCmd("dhcpcd", "-p", "-w", "-t", "15", iface); err == nil {
				_, _ = runCmd("dhcpcd", "-x", iface)
				return nil
			}
		}
	}
	if commandExists("udhcpc") {
		_, err := runCmd("udhcpc", "-i", iface, "-n", "-q", "-t", "5", "-T", "2")
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("no working DHCP client succeeded (tried dhclient/dhcpcd/udhcpc)")
}

func applyDHCPWithFallback(iface string) error {
	// Snapshot current state (best effort)
	prevCIDRs := currentGlobalCIDRs(iface, true) // IPv4 only for simplicity
	prevGW4 := currentDefaultGateway(iface, true)

	if err := applyDHCP(iface); err != nil {
		// Fallback: restore previous IP/gateway
		if len(prevCIDRs) > 0 && commandExists("ip") {
			_, _ = runCmd("ip", "addr", "flush", "dev", iface, "scope", "global")
			for _, c := range prevCIDRs {
				_, _ = runCmd("ip", "addr", "replace", c, "dev", iface)
			}
			if prevGW4 != "" {
				_, _ = runCmd("ip", "route", "replace", "default", "via", prevGW4, "dev", iface)
			}
			return fmt.Errorf("DHCP 获取失败，已尝试回退到设置前的 IP/网关（%v）: %v", strings.Join(prevCIDRs, ","), err)
		}
		return fmt.Errorf("DHCP 获取失败，且无可用的回退信息: %v", err)
	}
	return nil
}

func waitForIPv4(iface string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if ifaceHasIPv4(iface) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func ifaceHasIPv4(iface string) bool {
	obj, err := net.InterfaceByName(iface)
	if err != nil {
		return false
	}
	addrs, err := obj.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a.String())
		if err == nil && ip.To4() != nil {
			return true
		}
	}
	return false
}

func currentGlobalCIDRs(iface string, v4 bool) []string {
	ifaceObj, err := net.InterfaceByName(iface)
	if err != nil {
		return nil
	}
	addrs, err := ifaceObj.Addrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		isV4 := ipnet.IP.To4() != nil
		if isV4 != v4 {
			continue
		}
		ones, _ := ipnet.Mask.Size()
		out = append(out, fmt.Sprintf("%s/%d", ipnet.IP.String(), ones))
	}
	return out
}

func currentDefaultGateway(iface string, v4 bool) string {
	if v4 {
		m := defaultRouteMap("4")
		return m[iface]
	}
	m := defaultRouteMap("6")
	return m[iface]
}

func findUCINetworkSection(iface string) string {
	out, err := runCmd("uci", "-q", "show", "network")
	if err != nil {
		return ""
	}
	var fallback string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "network.") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "network."), "=")
		if !ok {
			continue
		}
		sec, opt, _ := strings.Cut(key, ".")
		if sec == "" || strings.HasPrefix(sec, "@") {
			continue
		}
		val = strings.Trim(val, "'\"")
		switch opt {
		case "":
			if sec == iface {
				fallback = sec
			}
		case "device", "ifname":
			for _, f := range strings.Fields(val) {
				if f == iface {
					return sec
				}
			}
		}
	}
	return fallback
}

func setDNSNetworkManager(iface string, dns []string) error {
	con := nmConnectionForIface(iface)
	if con == "" {
		return fmt.Errorf("无法确定网卡 %s 对应的 NetworkManager 连接", iface)
	}
	var v4, v6 []string
	for _, d := range dns {
		ip := net.ParseIP(d)
		if ip == nil {
			continue
		}
		if ip.To4() != nil {
			v4 = append(v4, d)
		} else {
			v6 = append(v6, d)
		}
	}
	if len(v4) > 0 {
		if _, err := runCmd("nmcli", "connection", "modify", con, "ipv4.dns", strings.Join(v4, ",")); err != nil {
			return fmt.Errorf("设置 NetworkManager IPv4 DNS 失败: %v", err)
		}
		if _, err := runCmd("nmcli", "connection", "modify", con, "ipv4.ignore-auto-dns", "yes"); err != nil {
			return fmt.Errorf("设置 NetworkManager IPv4 ignore-auto-dns 失败: %v", err)
		}
	}
	if len(v6) > 0 {
		if _, err := runCmd("nmcli", "connection", "modify", con, "ipv6.dns", strings.Join(v6, ",")); err != nil {
			return fmt.Errorf("设置 NetworkManager IPv6 DNS 失败: %v", err)
		}
		if _, err := runCmd("nmcli", "connection", "modify", con, "ipv6.ignore-auto-dns", "yes"); err != nil {
			return fmt.Errorf("设置 NetworkManager IPv6 ignore-auto-dns 失败: %v", err)
		}
	}
	if _, err := runCmd("nmcli", "connection", "up", con); err != nil {
		return fmt.Errorf("重新激活 NetworkManager 连接失败: %v", err)
	}
	return nil
}

func nmConnectionForIface(iface string) string {
	out, err := runCmd("nmcli", "-t", "-f", "GENERAL.CONNECTION", "device", "show", iface)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "GENERAL.CONNECTION:") {
			continue
		}
		v := strings.TrimSpace(strings.TrimPrefix(line, "GENERAL.CONNECTION:"))
		v = strings.ReplaceAll(v, `\:`, ":")
		if v != "" && v != "--" {
			return v
		}
	}
	return ""
}

func writeResolvConf(dns []string) error {
	const path = "/etc/resolv.conf"

	var kept []string
	if b, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "nameserver") {
				continue
			}
			kept = append(kept, line)
		}
		_ = os.WriteFile(path+".ipconfig.bak", b, 0644)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("读取 %s 失败: %v", path, err)
	}

	var sb strings.Builder
	for _, ns := range dns {
		fmt.Fprintf(&sb, "nameserver %s\n", ns)
	}
	body := strings.TrimLeft(strings.Join(kept, "\n"), "\n")
	if body != "" {
		sb.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			sb.WriteString("\n")
		}
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0644); err != nil {
		return fmt.Errorf("写入 %s 失败: %v", path, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// DHCP / configuration source detection
// ---------------------------------------------------------------------------

type dhcpLease struct {
	iface   string
	family  string
	address string
	gateway string
	dns     []string
	server  string
	source  string
}

type sourceHint struct {
	iface    string
	family   string
	ip       string
	gw       string
	dns      string
	evidence string
}

func detectConfigSources(resolv resolvConf, upstreams []dnsSource) []kv {
	cur4, cur6 := globalAddressesByIface()
	gw4 := defaultRouteMap("4")
	gw6 := defaultRouteMap("6")
	curDNS := effectiveDNSValues(resolv, upstreams)
	leases := collectDHCPLeases()
	hints := hintMap(collectSourceHints())

	leaseByKey := map[string][]dhcpLease{}
	interesting := map[string]bool{}
	for _, l := range leases {
		key := l.iface + "|" + l.family
		leaseByKey[key] = append(leaseByKey[key], l)
		interesting[l.iface] = true
	}
	for iface := range gw4 {
		interesting[iface] = true
	}
	for iface := range gw6 {
		interesting[iface] = true
	}
	for _, h := range hints {
		interesting[h.iface] = true
	}
	if len(interesting) == 0 {
		for iface := range cur4 {
			if !isLikelyVirtualIface(iface) {
				interesting[iface] = true
			}
		}
		for iface := range cur6 {
			if !isLikelyVirtualIface(iface) {
				interesting[iface] = true
			}
		}
	}

	var names []string
	for iface := range interesting {
		if iface != "" {
			names = append(names, iface)
		}
	}
	sort.Strings(names)

	var out []kv
	for _, iface := range names {
		if len(cur4[iface]) > 0 || gw4[iface] != "" || hasHintKey(hints, iface, "IPv4") || len(leaseByKey[iface+"|IPv4"]) > 0 {
			out = append(out, buildSourceLine(iface, "IPv4", leaseByKey[iface+"|IPv4"], hints[iface+"|IPv4"],
				cur4[iface], gw4[iface], curDNS, false))
		}
		if len(cur6[iface]) > 0 || gw6[iface] != "" || hasHintKey(hints, iface, "IPv6") || len(leaseByKey[iface+"|IPv6"]) > 0 {
			out = append(out, buildSourceLine(iface, "IPv6", leaseByKey[iface+"|IPv6"], hints[iface+"|IPv6"],
				cur6[iface], gw6[iface], curDNS, ipv6AddressIsDynamic(iface)))
		}
	}
	if len(out) == 0 {
		out = append(out, kv{"  ", "(no IP/gateway information found)"})
	}
	return out
}

func buildSourceLine(iface, family string, leases []dhcpLease, hint sourceHint, curAddrs []string, curGW string, curDNS []string, ipv6Dynamic bool) kv {
	ipState, gwState, dnsState := "unknown", "unknown", "unknown"
	var evidence []string

	if len(leases) > 0 {
		l := leases[len(leases)-1]
		evidence = append(evidence, l.source)
		if l.server != "" {
			evidence = append(evidence, "DHCP server "+l.server)
		}

		if l.address != "" {
			if containsString(curAddrs, l.address) {
				ipState = "DHCP"
			} else if len(curAddrs) == 0 {
				ipState = "DHCP (lease present; interface currently has no address)"
			} else {
				ipState = "DHCP lease (current address differs)"
			}
		}
		if l.gateway != "" {
			switch {
			case curGW == l.gateway:
				gwState = "DHCP"
			case curGW == "":
				gwState = "DHCP (lease: " + l.gateway + "; no current default gateway)"
			default:
				gwState = "overridden (DHCP: " + l.gateway + ")"
			}
		}
		if len(l.dns) > 0 {
			if intersectsString(curDNS, l.dns) {
				dnsState = "DHCP"
			} else {
				dnsState = "overridden (DHCP: " + strings.Join(l.dns, ", ") + ")"
			}
		}
	} else if hint.iface != "" {
		ipState, gwState, dnsState = hint.ip, hint.gw, hint.dns
		if hint.evidence != "" {
			evidence = append(evidence, hint.evidence)
		}
	} else if family == "IPv6" && ipv6Dynamic {
		ipState = "SLAAC/RA"
		if curGW != "" {
			gwState = "SLAAC/RA"
		}
		dnsState = "unknown (RA/DHCPv6)"
		evidence = append(evidence, "dynamic IPv6 address")
	}

	if ipState == "" {
		ipState = "unknown"
	}
	if gwState == "" {
		gwState = "unknown"
	}
	if dnsState == "" {
		dnsState = "unknown"
	}

	line := fmt.Sprintf("IP=%s, Gateway=%s, DNS=%s", ipState, gwState, dnsState)
	if len(evidence) > 0 {
		line += "  [" + strings.Join(uniq(evidence), "; ") + "]"
	}
	return kv{"  " + iface + " (" + family + ")", line}
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func intersectsString(a, b []string) bool {
	for _, x := range a {
		if containsString(b, x) {
			return true
		}
	}
	return false
}

func hasHintKey(m map[string]sourceHint, iface, family string) bool {
	h, ok := m[iface+"|"+family]
	return ok && h.iface != ""
}

func hintMap(hints []sourceHint) map[string]sourceHint {
	m := map[string]sourceHint{}
	for _, h := range hints {
		if h.iface == "" || h.family == "" {
			continue
		}
		k := h.iface + "|" + h.family
		if _, ok := m[k]; !ok {
			m[k] = h
		}
	}
	return m
}

func isLikelyVirtualIface(name string) bool {
	if strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "virbr") {
		return true
	}
	if strings.HasPrefix(name, "br-") && regexp.MustCompile(`^br-[0-9a-f]{12}$`).MatchString(name) {
		return true
	}
	return false
}

func effectiveDNSValues(resolv resolvConf, upstreams []dnsSource) []string {
	vals := append([]string{}, resolv.nameservers...)
	for _, u := range upstreams {
		f := strings.Fields(u.value)
		if len(f) > 0 {
			vals = append(vals, f[0])
		}
	}
	return uniq(vals)
}

func globalAddressesByIface() (map[string][]string, map[string][]string) {
	v4 := map[string][]string{}
	v6 := map[string][]string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return v4, v6
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				continue
			}
			if ip.To4() != nil {
				v4[iface.Name] = append(v4[iface.Name], ip.String())
			} else {
				v6[iface.Name] = append(v6[iface.Name], ip.String())
			}
		}
	}
	return v4, v6
}

func defaultRouteMap(family string) map[string]string {
	res := map[string]string{}
	if commandExists("ip") {
		args := []string{"route", "show", "default"}
		if family == "6" {
			args = []string{"-6", "route", "show", "default"}
		}
		if out, err := runCmd("ip", args...); err == nil {
			for _, line := range strings.Split(out, "\n") {
				gw := routeLineGateway(line)
				dev := routeLineDev(line)
				if gw == "" || dev == "" {
					continue
				}
				if _, ok := res[dev]; !ok {
					res[dev] = gw
				}
			}
			if len(res) > 0 {
				return res
			}
		}
	}
	if family == "6" {
		return procDefaultRouteMapIPv6()
	}
	return procDefaultRouteMapIPv4()
}

func procDefaultRouteMapIPv4() map[string]string {
	res := map[string]string{}
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return res
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	first := true
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			continue
		}
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		gw := hexToIPv4(fields[2])
		if gw == "" || gw == "0.0.0.0" {
			continue
		}
		if _, ok := res[fields[0]]; !ok {
			res[fields[0]] = gw
		}
	}
	return res
}

func procDefaultRouteMapIPv6() map[string]string {
	res := map[string]string{}
	f, err := os.Open("/proc/net/ipv6_route")
	if err != nil {
		return res
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(strings.TrimSpace(s.Text()))
		if len(fields) < 10 {
			continue
		}
		if fields[0] != "00000000000000000000000000000000" || fields[1] != "00" {
			continue
		}
		gw := hexToIPv6(fields[4])
		if gw == "" || gw == "::" {
			continue
		}
		if _, ok := res[fields[9]]; !ok {
			res[fields[9]] = gw
		}
	}
	return res
}

func ipv6AddressIsDynamic(iface string) bool {
	if !commandExists("ip") {
		return false
	}
	out, err := runCmd("ip", "-6", "addr", "show", "dev", iface)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "inet6" {
			continue
		}
		global := false
		dynamic := false
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "scope" && fields[i+1] == "global" {
				global = true
			}
		}
		for _, f := range fields {
			if f == "dynamic" {
				dynamic = true
			}
		}
		if global && dynamic {
			return true
		}
	}
	return false
}

func collectDHCPLeases() []dhcpLease {
	var all []dhcpLease
	all = append(all, collectSystemdNetworkdLeases()...)
	all = append(all, collectNetworkManagerLeases()...)
	all = append(all, collectDHCPCDLeases()...)
	all = append(all, collectDhclientLeases()...)

	seen := map[string]bool{}
	var out []dhcpLease
	for _, l := range all {
		k := l.iface + "|" + l.family + "|" + l.address + "|" + l.gateway
		if l.iface == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, l)
	}
	return out
}

func collectSystemdNetworkdLeases() []dhcpLease {
	const dir = "/run/systemd/netif/leases"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []dhcpLease
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		idx, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		iface, err := net.InterfaceByIndex(idx)
		if err != nil {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		vals := parseLeaseKV(string(b))
		l := dhcpLease{
			iface:   iface.Name,
			address: leaseValue(vals, "ADDRESS", "IP_ADDRESS"),
			gateway: leaseValue(vals, "ROUTER", "ROUTERS"),
			server:  leaseValue(vals, "SERVER_ADDRESS", "DHCP_SERVER"),
			source:  "systemd-networkd DHCP lease " + path,
		}
		if d := leaseValue(vals, "DNS", "DOMAIN_NAME_SERVERS", "DOMAIN_NAME_SERVER"); d != "" {
			l.dns = splitDNSList(d)
		}
		l.family = familyForIP(l.address)
		if l.address == "" && l.gateway == "" && len(l.dns) == 0 {
			continue
		}
		out = append(out, l)
	}
	return out
}

func collectNetworkManagerLeases() []dhcpLease {
	paths, _ := filepath.Glob("/var/lib/NetworkManager/*.lease")
	var out []dhcpLease
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		vals := parseLeaseKV(string(b))
		iface := ifaceFromLeaseFilename(filepath.Base(path))
		if iface == "" {
			iface = leaseValue(vals, "INTERFACE")
		}
		l := dhcpLease{
			iface:   iface,
			address: leaseValue(vals, "ADDRESS", "IP_ADDRESS"),
			gateway: leaseValue(vals, "ROUTER", "ROUTERS"),
			server:  leaseValue(vals, "SERVER_ADDRESS", "DHCP_SERVER"),
			source:  "NetworkManager DHCP lease " + path,
		}
		if d := leaseValue(vals, "DNS", "DOMAIN_NAME_SERVERS", "DOMAIN_NAME_SERVER"); d != "" {
			l.dns = splitDNSList(d)
		}
		l.family = familyForIP(l.address)
		if l.address == "" && l.gateway == "" && len(l.dns) == 0 {
			continue
		}
		out = append(out, l)
	}
	return out
}

func collectDHCPCDLeases() []dhcpLease {
	paths, _ := filepath.Glob("/var/lib/dhcpcd/*.lease")
	var out []dhcpLease
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		vals := parseLeaseKV(string(b))
		iface := leaseValue(vals, "INTERFACE")
		if iface == "" {
			iface = ifaceFromLeaseFilename(filepath.Base(path))
		}
		l := dhcpLease{
			iface:   iface,
			address: leaseValue(vals, "IP_ADDRESS", "ADDRESS"),
			gateway: leaseValue(vals, "ROUTERS", "ROUTER"),
			server:  leaseValue(vals, "DHCP_SERVER", "SERVER_ADDRESS"),
			source:  "dhcpcd lease " + path,
		}
		if d := leaseValue(vals, "DOMAIN_NAME_SERVERS", "DOMAIN_NAME_SERVER", "DNS"); d != "" {
			l.dns = splitDNSList(d)
		}
		l.family = familyForIP(l.address)
		if l.address == "" && l.gateway == "" && len(l.dns) == 0 {
			continue
		}
		out = append(out, l)
	}
	return out
}

func collectDhclientLeases() []dhcpLease {
	paths, _ := filepath.Glob("/var/lib/dhcp/*.leases")
	var out []dhcpLease
	reBlock := regexp.MustCompile(`(?s)lease\s*\{(.*?)\}`)
	reIface := regexp.MustCompile(`interface\s+"([^"]+)"`)
	reAddr := regexp.MustCompile(`fixed-address\s+([^;]+);`)
	reRouter := regexp.MustCompile(`option\s+routers\s+([^;]+);`)
	reDNS := regexp.MustCompile(`option\s+domain-name-servers\s+([^;]+);`)

	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, m := range reBlock.FindAllStringSubmatch(string(b), -1) {
			block := m[1]
			iface := ""
			if mm := reIface.FindStringSubmatch(block); mm != nil {
				iface = mm[1]
			}
			l := dhcpLease{iface: iface, source: "dhclient lease " + path}
			if mm := reAddr.FindStringSubmatch(block); mm != nil {
				l.address = strings.TrimSpace(mm[1])
			}
			if mm := reRouter.FindStringSubmatch(block); mm != nil {
				f := strings.Fields(strings.ReplaceAll(mm[1], ",", " "))
				if len(f) > 0 {
					l.gateway = f[0]
				}
			}
			if mm := reDNS.FindStringSubmatch(block); mm != nil {
				l.dns = splitDNSList(mm[1])
			}
			l.family = familyForIP(l.address)
			if l.iface == "" || (l.address == "" && l.gateway == "" && len(l.dns) == 0) {
				continue
			}
			out = append(out, l)
		}
	}
	return out
}

func parseLeaseKV(s string) map[string]string {
	out := map[string]string{}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}

func leaseValue(vals map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := vals[strings.ToUpper(k)]; ok && v != "" {
			return v
		}
	}
	return ""
}

func splitDNSList(s string) []string {
	s = strings.ReplaceAll(s, ",", " ")
	return uniq(strings.Fields(s))
}

func familyForIP(s string) string {
	ip := net.ParseIP(s)
	if ip == nil {
		return "IPv4"
	}
	if ip.To4() != nil {
		return "IPv4"
	}
	return "IPv6"
}

func ifaceFromLeaseFilename(base string) string {
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if strings.HasSuffix(base, "-"+iface.Name+".lease") || base == iface.Name+".lease" {
				return iface.Name
			}
		}
	}
	name := strings.TrimSuffix(base, ".lease")
	if idx := strings.LastIndex(name, "-"); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func collectSourceHints() []sourceHint {
	var out []sourceHint
	out = append(out, openWrtSourceHints()...)
	out = append(out, nmSourceHints()...)
	out = append(out, ifupdownSourceHints()...)
	out = append(out, androidSourceHints()...)
	return out
}

func openWrtSourceHints() []sourceHint {
	if !isOpenWrt() {
		return nil
	}
	secs := parseUCIConfig("/etc/config/network")
	var out []sourceHint
	for _, s := range secs {
		if s.typ != "interface" {
			continue
		}
		proto := firstUCIOpt(s.opts, "proto")
		if proto == "" {
			continue
		}
		var devs []string
		devs = append(devs, strings.Fields(firstUCIOpt(s.opts, "device"))...)
		devs = append(devs, strings.Fields(firstUCIOpt(s.opts, "ifname"))...)
		if len(devs) == 0 {
			devs = []string{s.name}
		}
		for _, dev := range uniq(devs) {
			evidence := "OpenWrt UCI /etc/config/network: " + s.name + " proto=" + proto
			h4 := sourceHint{iface: dev, family: "IPv4", evidence: evidence}
			switch proto {
			case "dhcp":
				h4.ip, h4.gw, h4.dns = "DHCP", "DHCP", "DHCP"
				if firstUCIOpt(s.opts, "peerdns") == "0" || len(s.opts["dns"]) > 0 {
					h4.dns = "manual/static (UCI override)"
				}
			case "static":
				h4.ip, h4.gw = "static", "static"
				if len(s.opts["dns"]) > 0 {
					h4.dns = "static"
				} else {
					h4.dns = "unknown"
				}
			case "dhcpv6":
				// Added as IPv6 below.
			case "none":
				h4.ip, h4.gw, h4.dns = "disabled", "disabled", "disabled"
			default:
				h4.ip, h4.gw, h4.dns = "non-DHCP ("+proto+")", "non-DHCP ("+proto+")", "unknown"
			}
			if proto != "dhcpv6" {
				out = append(out, h4)
			}
			if proto == "static" || proto == "dhcpv6" {
				h6 := sourceHint{iface: dev, family: "IPv6", evidence: evidence}
				if proto == "dhcpv6" {
					h6.ip, h6.gw, h6.dns = "DHCPv6", "DHCPv6", "DHCPv6"
				} else {
					h6.ip, h6.gw = "static", "static"
					if len(s.opts["dns"]) > 0 {
						h6.dns = "static"
					} else {
						h6.dns = "unknown"
					}
				}
				out = append(out, h6)
			}
		}
	}
	return out
}

type uciSection struct {
	typ  string
	name string
	opts map[string][]string
}

func parseUCIConfig(path string) []uciSection {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var secs []uciSection
	var cur *uciSection
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cmd, key, val := splitUCILine(line)
		switch cmd {
		case "config":
			secs = append(secs, uciSection{typ: key, name: trimUCIQuotes(val), opts: map[string][]string{}})
			cur = &secs[len(secs)-1]
		case "option", "list":
			if cur != nil && key != "" {
				cur.opts[key] = append(cur.opts[key], trimUCIQuotes(val))
			}
		}
	}
	return secs
}

func splitUCILine(line string) (cmd, key, val string) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", "", ""
	}
	cmd = fields[0]
	if len(fields) >= 2 {
		key = fields[1]
	}
	if len(fields) >= 3 {
		idx := strings.Index(line, key)
		if idx >= 0 {
			val = strings.TrimSpace(line[idx+len(key):])
		}
	}
	return cmd, key, val
}

func trimUCIQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func firstUCIOpt(opts map[string][]string, key string) string {
	if v, ok := opts[key]; ok && len(v) > 0 {
		return v[0]
	}
	return ""
}

func nmSourceHints() []sourceHint {
	if !commandExists("nmcli") || !networkManagerActive() {
		return nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []sourceHint
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		con := nmConnectionForIface(iface.Name)
		if con == "" {
			continue
		}
		raw, err := runCmd("nmcli", "-t", "-f",
			"ipv4.method,ipv6.method,ipv4.dns,ipv6.dns,ipv4.ignore-auto-dns,ipv6.ignore-auto-dns",
			"connection", "show", con)
		if err != nil {
			continue
		}
		vals := parseNmcliKV(raw)
		for _, family := range []string{"IPv4", "IPv6"} {
			method := vals["ipv4.method"]
			dnsOpt := vals["ipv4.dns"]
			ignore := vals["ipv4.ignore-auto-dns"]
			if family == "IPv6" {
				method = vals["ipv6.method"]
				dnsOpt = vals["ipv6.dns"]
				ignore = vals["ipv6.ignore-auto-dns"]
			}
			if method == "" || method == "disabled" {
				continue
			}
			h := sourceHint{
				iface:    iface.Name,
				family:   family,
				evidence: "NetworkManager connection '" + con + "' " + strings.ToLower(family) + ".method=" + method,
			}
			switch method {
			case "auto", "dhcp":
				h.ip, h.gw, h.dns = "DHCP", "DHCP", "DHCP"
				if ignore == "yes" || dnsOpt != "" {
					h.dns = "manual/static (NetworkManager override)"
				}
			case "manual":
				h.ip, h.gw = "static", "static"
				if dnsOpt != "" {
					h.dns = "static"
				} else {
					h.dns = "unknown"
				}
			case "link-local":
				h.ip, h.gw, h.dns = "link-local", "link-local", "unknown"
			default:
				h.ip, h.gw, h.dns = method, method, "unknown"
			}
			out = append(out, h)
		}
	}
	return out
}

func parseNmcliKV(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.ReplaceAll(strings.TrimSpace(line[idx+1:]), `\:`, ":")
		out[k] = v
	}
	return out
}

func ifupdownSourceHints() []sourceHint {
	b, err := os.ReadFile("/etc/network/interfaces")
	if err != nil {
		return nil
	}
	var out []sourceHint
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "iface" {
			continue
		}
		iface, fam, method := fields[1], fields[2], fields[3]
		family := ""
		switch fam {
		case "inet":
			family = "IPv4"
		case "inet6":
			family = "IPv6"
		default:
			continue
		}
		h := sourceHint{iface: iface, family: family, evidence: "/etc/network/interfaces iface " + iface + " " + fam + " " + method}
		switch method {
		case "dhcp":
			h.ip, h.gw, h.dns = "DHCP", "DHCP", "DHCP"
		case "static":
			h.ip, h.gw, h.dns = "static", "static", "static"
		case "manual":
			h.ip, h.gw, h.dns = "manual", "manual", "unknown"
		default:
			continue
		}
		out = append(out, h)
	}
	return out
}

func androidSourceHints() []sourceHint {
	if !isAndroid() || !commandExists("getprop") {
		return nil
	}
	raw, err := runCmd("getprop")
	if err != nil {
		return nil
	}
	props := map[string]string{}
	re := regexp.MustCompile(`^\[([^\]]+)\]:\s*\[(.*)\]$`)
	for _, line := range strings.Split(raw, "\n") {
		if m := re.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			props[m[1]] = m[2]
		}
	}
	ifaceSet := map[string]bool{}
	for k := range props {
		if !strings.HasPrefix(k, "dhcp.") {
			continue
		}
		parts := strings.Split(k, ".")
		if len(parts) >= 3 && parts[1] != "" {
			ifaceSet[parts[1]] = true
		}
	}
	var out []sourceHint
	for iface := range ifaceSet {
		h := sourceHint{iface: iface, family: "IPv4", evidence: "Android getprop dhcp." + iface + ".*"}
		if props["dhcp."+iface+".ipaddress"] != "" {
			h.ip = "DHCP"
		} else {
			h.ip = "unknown"
		}
		if props["dhcp."+iface+".gateway"] != "" {
			h.gw = "DHCP"
		} else {
			h.gw = "unknown"
		}
		if props["dhcp."+iface+".dns1"] != "" || props["dhcp."+iface+".dns2"] != "" {
			h.dns = "DHCP"
		} else {
			h.dns = "unknown"
		}
		out = append(out, h)
	}
	return out
}
