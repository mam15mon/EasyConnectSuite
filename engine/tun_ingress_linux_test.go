package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/netlink"
	"golang.org/x/sys/unix"
)

type linuxEchoBackend struct{ tcp, udp string }

func (b linuxEchoBackend) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	target := b.tcp
	if network == "udp" {
		target = b.udp
	}
	return (&net.Dialer{}).DialContext(ctx, network, target)
}
func (linuxEchoBackend) DNS(context.Context, []byte) ([]byte, []string, error) { return nil, nil, nil }

func TestLinuxTUNIngressTCPUDP(t *testing.T) {
	if os.Getenv("ECS_LINUX_TUN_SYSTEM_TEST") != "1" {
		t.Skip("requires isolated Linux network namespace and TUN privileges")
	}
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err = netlink.LinkSetUp(lo); err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	go func() {
		for {
			c, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udp.WriteTo(buf[:n], addr)
		}
	}()
	spec := linuxTestSpec()
	spec.Prefixes = []string{"198.18.61.0/24"}
	ingress, err := StartLinuxTUNIngress(context.Background(), spec, linuxEchoBackend{tcp: tcp.Addr().String(), udp: udp.LocalAddr().String()})
	if err != nil {
		t.Fatal(err)
	}
	defer ingress.Close()
	// DNS uses a separate address; TCP NAT must retain its own return route.
	_, peer, _ := net.ParseCIDR("100.126.128.2/32")
	peerRoutes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: peer, Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_DST|netlink.RT_FILTER_TABLE)
	if err != nil || len(peerRoutes) != 1 || peerRoutes[0].LinkIndex != ingress.backend.(*linuxRoutes).index {
		t.Fatalf("system TCP peer route missing or not owned: %+v %v", peerRoutes, err)
	}
	for _, network := range []string{"tcp4", "udp4"} {
		t.Run(network, func(t *testing.T) {
			conn, err := net.DialTimeout(network, "198.18.61.2:12345", 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			payload := []byte("linux-ingress-" + network)
			if _, err = conn.Write(payload); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(payload))
			if _, err = io.ReadFull(conn, got); err != nil {
				t.Fatal(err)
			}
			if string(got) != string(payload) {
				t.Fatalf("unexpected payload: %q", got)
			}
		})
	}
	active, err := net.DialTimeout("tcp4", "198.18.61.2:12345", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if _, err = active.Write([]byte("still-active")); err != nil {
		t.Fatal(err)
	}
	if _, err = io.ReadFull(active, make([]byte, len("still-active"))); err != nil {
		t.Fatal(err)
	}
	name := ingress.name
	if err := ingress.Close(); err != nil {
		t.Fatal(err)
	}
	_ = active.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err = active.Read(make([]byte, 1)); err == nil {
		t.Fatal("active connection survived ingress close")
	}
	if _, err := net.InterfaceByName(name); err == nil {
		t.Fatal("interface still exists after ingress close")
	}
	peerRoutes, err = netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: peer, Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_DST|netlink.RT_FILTER_TABLE)
	if err != nil || len(peerRoutes) != 0 {
		t.Fatalf("system TCP peer route remained after close: %+v %v", peerRoutes, err)
	}
}

func TestLinuxTUNIngressPartialRouteFailure(t *testing.T) {
	if os.Getenv("ECS_LINUX_TUN_SYSTEM_TEST") != "1" {
		t.Skip("requires isolated Linux network namespace and TUN privileges")
	}
	other, name, err := createLinuxTUN(context.Background(), linuxTestSpec())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	if err = netlink.LinkSetUp(link); err != nil {
		t.Fatal(err)
	}
	_, conflict, _ := net.ParseCIDR("198.18.82.0/24")
	if err = netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: conflict, Scope: netlink.SCOPE_LINK, Table: unix.RT_TABLE_MAIN}); err != nil {
		t.Fatal(err)
	}
	spec := linuxTestSpec()
	spec.Prefixes = []string{"198.18.81.0/24", "198.18.82.0/24"}
	ingress, err := StartLinuxTUNIngress(context.Background(), spec, linuxEchoBackend{})
	if ingress != nil {
		ingress.Close()
		t.Fatal("conflicting ingress created")
	}
	if err == nil {
		t.Fatal("route conflict accepted")
	}
	if errors.Is(err, os.ErrClosed) {
		t.Fatalf("successful cleanup reported as failure: %v", err)
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: conflict, Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_DST|netlink.RT_FILTER_TABLE)
	if err != nil || len(routes) != 1 || routes[0].LinkIndex != link.Attrs().Index {
		t.Fatalf("other route changed: %+v %v", routes, err)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range ifaces {
		if len(iface.Name) >= 3 && iface.Name[:3] == "ecs" && iface.Name != name {
			t.Fatal("failed ingress interface remained")
		}
	}
}

func TestLinuxTUNIngressRequiresDNSServiceBeforeCreatingInterface(t *testing.T) {
	spec := linuxTestSpec()
	spec.Names = []string{"example.invalid"}
	// This must reject unavailable resolved before attempting device creation.
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+t.TempDir()+"/missing")
	ingress, err := StartLinuxTUNIngress(context.Background(), spec, linuxEchoBackend{})
	if ingress != nil {
		ingress.Close()
		t.Fatal("unsupported DNS attachment created")
	}
	if err == nil || !strings.Contains(err.Error(), "root Worker") && !errors.Is(err, errResolvedNotSent) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLinuxTUNIngressDNSLifecycle(t *testing.T) {
	if os.Getenv("ECS_LINUX_TUN_SYSTEM_TEST") != "1" {
		t.Skip("requires isolated Linux network namespace and TUN privileges")
	}
	spec := linuxTestSpec()
	spec.Names = []string{"example.invalid"}
	var calls []string
	call := func(_ context.Context, method string, args ...any) error {
		calls = append(calls, method)
		if len(args) == 0 || args[0].(int32) <= 0 {
			t.Fatalf("invalid DNS interface: %v", args)
		}
		return nil
	}
	ingress, err := startLinuxTUNIngressWithDNS(context.Background(), spec, linuxEchoBackend{}, call)
	if err != nil {
		t.Fatal(err)
	}
	name := ingress.name
	if err = ingress.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"SetLinkDefaultRoute", "SetLinkDNS", "SetLinkDomains"}) {
		t.Fatalf("DNS calls: %v", calls)
	}
	if _, err = net.InterfaceByName(name); err == nil {
		t.Fatal("TUN survived DNS cleanup")
	}
}

func TestLinuxTUNIngressDNSFailureCleanup(t *testing.T) {
	if os.Getenv("ECS_LINUX_TUN_SYSTEM_TEST") != "1" {
		t.Skip("requires isolated Linux network namespace and TUN privileges")
	}
	for _, unknownOutcome := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknownOutcome=%t", unknownOutcome), func(t *testing.T) {
			tunPolicies.Lock()
			previous := make(map[*tunIngress]bool, len(tunPolicies.claims))
			for ingress := range tunPolicies.claims {
				previous[ingress] = true
			}
			tunPolicies.Unlock()
			t.Cleanup(func() {
				tunPolicies.Lock()
				defer tunPolicies.Unlock()
				for ingress := range tunPolicies.claims {
					if !previous[ingress] {
						delete(tunPolicies.claims, ingress)
					}
				}
			})
			other, otherName, err := createLinuxTUN(context.Background(), linuxTestSpec())
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			spec := linuxTestSpec()
			spec.Slot = 12
			spec.Names = []string{"example.invalid"}
			domainErr := errors.New("synthetic domain error")

			var calls []string
			call := func(_ context.Context, method string, _ ...any) error {
				calls = append(calls, method)
				if method == "SetLinkDomains" {
					if unknownOutcome {
						return errors.Join(domainErr, errResolvedOutcomeUnknown)
					}
					return domainErr
				}
				return nil
			}
			ingress, err := startLinuxTUNIngressWithDNS(context.Background(), spec, linuxEchoBackend{}, call)
			if ingress != nil {
				ingress.Close()
				t.Fatal("failed DNS attached")
			}
			if !errors.Is(err, domainErr) {
				t.Fatalf("missing configuration error: %v", err)
			}
			var cleanup *TUNCleanupError
			if errors.Is(err, errResolvedOutcomeUnknown) != unknownOutcome || errors.As(err, &cleanup) != unknownOutcome {
				t.Fatalf("incorrect cleanup state: %v", err)
			}
			want := []string{"SetLinkDefaultRoute", "SetLinkDNS", "SetLinkDomains"}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("calls: %v", calls)
			}
			if _, err := net.InterfaceByName(otherName); err != nil {
				t.Fatalf("other interface removed: %v", err)
			}
			ifaces, err := net.Interfaces()
			if err != nil {
				t.Fatal(err)
			}
			for _, iface := range ifaces {
				if strings.HasPrefix(iface.Name, "ecs") && iface.Name != otherName {
					t.Fatalf("failed TUN remained: %s", iface.Name)
				}
			}
		})
	}
}

type failingDNSClaimBackend struct {
	*fakeRoutes
	failure error
}

func (b *failingDNSClaimBackend) setDNS([]string) error { return b.failure }

func TestLinuxFailedAttachRetainsClaimsWhenCleanupFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	failure := errors.New("synthetic DNS failure")
	backend := &failingDNSClaimBackend{fakeRoutes: &fakeRoutes{present: map[string]bool{}}, failure: failure}
	ingress := &tunIngress{ctx: ctx, cancel: cancel, dns: "100.126.128.2", backend: backend, routes: newRouteManager(backend)}
	defer func() { tunPolicies.Lock(); delete(tunPolicies.claims, ingress); tunPolicies.Unlock() }()
	spec := linuxTestSpec()
	spec.Prefixes = []string{"192.0.2.0/24"}
	spec.Names = []string{"example.invalid"}
	if err := ingress.UpdateSpec(context.Background(), spec); !errors.Is(err, failure) {
		t.Fatalf("update: %v", err)
	}
	if err := ingress.Close(); !errors.Is(err, failure) {
		t.Fatalf("cleanup: %v", err)
	}
	tunPolicies.Lock()
	err := checkTUNConflicts(&tunIngress{}, spec.Prefixes, spec.Names)
	_, retained := tunPolicies.claims[ingress]
	tunPolicies.Unlock()
	if !retained || err == nil {
		t.Fatalf("failed cleanup released claims: retained=%t conflict=%v", retained, err)
	}
}

func TestLinuxFailedAttachReleasesClaimsAfterSuccessfulCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	failure := errors.New("synthetic DNS failure")
	backend := &failingDNSClaimBackend{fakeRoutes: &fakeRoutes{present: map[string]bool{}}, failure: failure}
	ingress := &tunIngress{ctx: ctx, cancel: cancel, dns: "100.126.128.2", backend: backend, routes: newRouteManager(backend)}
	spec := linuxTestSpec()
	spec.Prefixes = []string{"192.0.2.0/24"}
	if err := ingress.UpdateSpec(context.Background(), spec); !errors.Is(err, failure) {
		t.Fatalf("update: %v", err)
	}
	backend.failure = nil
	if err := ingress.Close(); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	tunPolicies.Lock()
	_, retained := tunPolicies.claims[ingress]
	tunPolicies.Unlock()
	if retained {
		t.Fatal("successful cleanup retained claims")
	}
}
