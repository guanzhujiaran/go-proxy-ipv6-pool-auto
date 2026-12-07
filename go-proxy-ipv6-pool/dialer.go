package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"time"
)

// 拨号参数做成变量（可用环境变量覆盖）：坏出口是「确定不通」，早放弃早换比长等更划算。
// 实测可用出口建连只需 165ms~1.1s（首包触发邻居解析时约 1.1s），5s 余量充足。
var (
	// dialTimeout 单次随机出口的拨号超时：超过该时间仍未连通，就认为这个出口不可用
	dialTimeout = 5 * time.Second
	// dialMaxAttempts 建立一条连接最多尝试的随机出口数量
	dialMaxAttempts = 5
	// requestTimeout 单次客户端请求的总超时（拨号重试 + 等待响应），超过后直接回 504
	requestTimeout = time.Duration(dialMaxAttempts)*dialTimeout + 20*time.Second
)

// initDialTuning 从环境变量读取拨号参数，需在 godotenv 加载之后调用
func initDialTuning() {
	dialTimeout = time.Duration(envInt("DIAL_TIMEOUT_SECONDS", int(dialTimeout/time.Second))) * time.Second
	dialMaxAttempts = envInt("DIAL_MAX_ATTEMPTS", dialMaxAttempts)
	requestTimeout = time.Duration(dialMaxAttempts)*dialTimeout + 20*time.Second
	log.Printf("拨号参数：单次超时 %s，最多 %d 个随机出口，请求总超时 %s",
		dialTimeout, dialMaxAttempts, requestTimeout)
}

// dialWithRandomIPv6 用随机 IPv6 出口拨号；单次超过 dialTimeout 未连通或拨号出错时，
// 换一个随机出口重试，最多 dialMaxAttempts 次。
// tag 只用于日志区分调用方（如 "[http]"、"[http] CONNECT"、"[socks5]"）。
// 返回已建立的连接，以及该连接实际使用的出口地址（已加方括号）。
func dialWithRandomIPv6(ctx context.Context, tag, network, addr string) (net.Conn, string, error) {
	// 目标没有 IPv6 地址时，随机 IPv6 出口不可用：LocalAddr 是池内的 IPv6 地址，
	// Go 拿它去连 IPv4 目标会直接报 "no suitable address found"，无论重试多少次都一样。
	// 典型目标：B 站风控指纹域名 hdaa.shuzilm.cn（只有 A 记录）——指纹取不到时
	// 前端会静默放弃发布，评论表现为「点击无反应、也不出 captcha」。
	// 这类目标回落到宿主默认路由（IPv4），IPv6 池本就不覆盖它们。
	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		// 不带端口的目标无法拨号，保留原始目标交给后面的解析/拨号报出可读错误
		host = addr
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil {
			return dialViaDefaultRoute(ctx, tag, network, addr)
		}
	} else if !hostHasIPv6Addr(ctx, tag, host) {
		return dialViaDefaultRoute(ctx, tag, network, addr)
	}

	var lastErr error
	for attempt := 1; attempt <= dialMaxAttempts; attempt++ {
		// 取源地址：默认（NDP_BACKEND=userspace）每个请求都在 /64 内取全新随机地址，
		// 整段代答不产生内核条目；kernel 后端才会走地址池复用（条目数受池大小限制，见 proxy_ndp.go）。
		poolCidr := pool.CIDR()
		if poolCidr == "" {
			// 池前缀还没就绪（宿主刚开机 / 光猫刚重启），没有源地址可用
			requestPoolRecheck()
			return nil, "", fmt.Errorf("pool prefix not ready yet")
		}
		exitIP, err := pickExitIP(poolCidr)
		if err != nil {
			// 选不出出口地址与出口是否可用无关，重试没有意义
			log.Printf("%s pick exit ip error: %v", tag, err)
			return nil, "", err
		}
		outgoingIP := "[" + exitIP + "]"

		// 该地址不在网卡上，CPE 回程前要先解析它：必须让内核替它代答 NS，
		// 否则 NS 无人应答，CPE 一直 INCOMPLETE，dial 必然 i/o timeout（见 proxy_ndp.go）。
		// 同一地址在刷新窗口内被复用时不会再 exec `ip`。
		proxyNeighborAdd(exitIP)

		localAddr, err := net.ResolveTCPAddr("tcp", outgoingIP+":0")
		if err != nil {
			lastErr = err
			log.Printf("%s Resolve local address %s error: %v", tag, outgoingIP, err)
			continue
		}

		dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
		dialer := net.Dialer{
			LocalAddr: localAddr,
		}
		start := time.Now()
		conn, err := dialer.DialContext(dialCtx, network, addr)
		cancel()
		if err == nil {
			return conn, outgoingIP, nil
		}

		lastErr = err
		// 单个随机出口失败是常态（换下一个即可），只在 debug 模式逐条打印
		debugLog("%s dial %s via %s failed in %s (%d/%d): %v",
			tag, addr, outgoingIP, time.Since(start).Round(time.Millisecond), attempt, dialMaxAttempts, err)
	}
	log.Printf("%s dial %s failed, all %d random exits exhausted", tag, addr, dialMaxAttempts)
	// 全部随机出口都不通，最可能是池前缀已失效（光猫换了前缀、本地还留着旧地址）：
	// 立刻让 monitor 复查一次，而不是等下一个定时周期。
	requestPoolRecheck()
	return nil, "", lastErr
}

// hostHasIPv6Addr 解析域名，判断是否存在 IPv6（AAAA）地址。
// 解析失败时按「有 IPv6」处理：真正的拨号会再次解析并给出可读错误，
// 避免 DNS 瞬时抖动把本可走代理的请求错误地切到默认路由（IPv4 直连）。
func hostHasIPv6Addr(ctx context.Context, tag, host string) bool {
	lookupCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		log.Printf("%s resolve %s failed: %v", tag, host, err)
		return true
	}
	for _, addr := range addrs {
		if addr.IP.To4() == nil {
			return true
		}
	}
	return false
}

// dialViaDefaultRoute 目标只有 IPv4 地址时的兜底：无法绑定 IPv6 出口源地址，
// 只能走宿主默认路由（IPv4）。出口 IP 不受 IPv6 池控制，但这类目标本就不在池的能力范围内。
func dialViaDefaultRoute(ctx context.Context, tag, network, addr string) (net.Conn, string, error) {
	start := time.Now()
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		log.Printf("%s dial %s via default route failed: %v", tag, addr, err)
		return nil, "", err
	}
	debugLog("%s dial %s via default route -> %s, dial in %s", tag, addr,
		conn.RemoteAddr(), time.Since(start).Round(time.Millisecond))
	return conn, "default", nil
}
