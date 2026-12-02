package main

//go:generate mkdir -p bpf
import (
	"context"
	"encoding/binary"
	"fmt"
	rand "math/rand/v2"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	LOG "charm.land/log/v2"
	network_bpf "github.com/Ceald1/dalgona/app/bpf/network"
	dK8s "github.com/Ceald1/dalgona/app/k8s_d"
	metrics "github.com/Ceald1/dalgona/app/metrics"
	IPTables "github.com/Ceald1/dalgona/app/networking"
	wireguard "github.com/Ceald1/dalgona/app/wireguard"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	K "k8s.io/client-go/kubernetes"
)

const (
	MAX_ROTATE_TIME = 300
	MIN_ROTATE_TIME = 120
)

var (
	log = LOG.NewWithOptions(os.Stdout, LOG.Options{
		ReportTimestamp: true,
		Formatter:       LOG.LogfmtFormatter, // or log.JSONFormatter
	})
)

// ReloadKeys re-reads peers from the k8s secret into conf (mutex-protected).
func ReloadKeys(client *K.Clientset, conf *wireguard.Conf, mu *sync.RWMutex, wg_cfg *wgctrl.Client) {

	var isUpdated bool = false
	peerMap, err := dK8s.MakePeerMap(client)
	if err != nil {
		log.Fatal(err.Error())
	}

	go func() {
		if err := dK8s.WatchKeyUpdates(client, &peerMap, &isUpdated, mu); err != nil {
			log.Fatal(err.Error())
		}
	}()
	for {
		if isUpdated != false {
			conf.Peers = make([]wireguard.Peer, 0)
			mu.Lock()
			for _, peer := range peerMap {
				conf.Peers = append(conf.Peers, peer)
			}
			mu.Unlock()
			cfg, err := wireguard.NewClient(*conf)
			if err != nil {
				log.Fatal(err.Error())
			}
			wg_cfg = cfg
			isUpdated = false // reset isUpdated
		}
	}

	// peers, err := dK8s.GetPeers(client)
	// if err != nil {
	// 	log.Warn(err.Error())
	// 	return
	// }
	// mu.Lock()
	// conf.Peers = peers
	// mu.Unlock()
	// cfg, err := wireguard.NewClient(*conf)
	// if err != nil {
	// 	log.Fatal("failed to create new config when reloading: %v", err)
	// }
	// wg_cfg = cfg
}

func NewConf() wireguard.Conf {
	var conf wireguard.Conf
	privkey, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		log.Fatal(err)
	}
	k8sClient, err := dK8s.NewClient()
	if err != nil {
		log.Fatal(err)
	}
	if err := dK8s.UpdateSecret(k8sClient, nil, &privkey); err != nil {
		log.Fatal(err)
	}
	time.Sleep(time.Duration(rand.IntN(30)) * time.Second)

	port, err := strconv.Atoi(os.Getenv("WG_PORT"))
	if err != nil {
		port = 51820 // default; err is intentionally not fatal
	}
	conf.Port = port
	conf.PrivateKey = privkey

	conf.Peers, err = dK8s.GetPeers(k8sClient)
	if err != nil {
		log.Fatal(fmt.Sprintf("failed to get peers: %v", err))
	}
	return conf
}

// rotate every 5 to 2 minutes (random) and make sure to run in go routine, function will also make a new wireguard client, will just update the pointer to it to prevent issues
func RotateKeys(oldConf *wireguard.Conf, oldWGClient *wgctrl.Client) {
	var mu sync.RWMutex
	for {
		interval := rand.IntN(MAX_ROTATE_TIME-MIN_ROTATE_TIME+1) + MIN_ROTATE_TIME
		time.Sleep(time.Duration(interval) * time.Second)
		log.Info("updating keys...")
		mu.Lock()
		newConf := NewConf()
		*oldConf = newConf
		log.Info("replaced old config")
		var err error
		newWGClient, err := wireguard.NewClient(*oldConf)
		if err != nil {
			log.Warn(err.Error())
			mu.Unlock()
			continue
		}
		log.Info("made a new client..")
		_ = oldWGClient.Close()
		oldWGClient = newWGClient
		mu.Unlock()
		log.Info("done!")

	}

}

// GetPodIPs syncs the pod IP map into BPF until ctx is cancelled.
func GetPodIPs(ctx context.Context, client *K.Clientset, bpfHandle *network_bpf.NetworkMaps) {
	ips, err := dK8s.GetIPs(client)
	if err != nil {
		log.Warn(fmt.Sprintf("failed to get IPs: %v", err.Error()))
	}
	if ips == nil {
		ips = make(map[string]string) // adjust type to match what GetIPs returns
	}

	var mu sync.RWMutex

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	go func() {
		if err := dK8s.WatchIPs(client, &ips, &mu); err != nil {
			log.Warn("failed to watch for IPs %v", err)
			stop()
		}
	}()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	prev := map[uint32]struct{}{}

	for {
		if iface, err := net.InterfaceByName("cni0"); err == nil {
			if addrs, err := iface.Addrs(); err == nil {
				for _, a := range addrs {
					if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
						mu.Lock()
						ips["cni0-gateway"] = ipn.IP.String()
						mu.Unlock()
						break
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			log.Info("Stopping loop and shutting down watcher...")
			return

		case <-ticker.C:
			mu.RLock()
			keys := make([]uint32, 0, len(ips))
			values := make([]network_bpf.NetworkStrKey, 0, len(ips))
			current := make(map[uint32]struct{}, len(ips))

			for name, ipStr := range ips { // key is service, value is ip
				ip, err := ipv4ToBe32(ipStr)
				if err != nil {
					log.Warn(err.Error())
					continue
				}

				var value network_bpf.NetworkStrKey
				maxCopy := len(name)
				if maxCopy >= len(value.Name) {
					maxCopy = len(value.Name) - 1
					log.Warnf("service name %q truncated to %d bytes", name, maxCopy)
				}
				for i := 0; i < maxCopy; i++ {
					value.Name[i] = int8(name[i])
				}

				keys = append(keys, ip)
				values = append(values, value)
				current[ip] = struct{}{}
			}
			mu.RUnlock()

			if len(keys) > 0 {
				if _, err := bpfHandle.IpsMap.BatchUpdate(keys, values, &ebpf.BatchOptions{
					Flags: uint64(ebpf.UpdateAny),
				}); err != nil {
					log.Warn(fmt.Sprintf("failed to update map in batch: %v", err))
				}
			}

			// remove entries that no longer exist
			for k := range prev {
				if _, ok := current[k]; !ok {
					if err := bpfHandle.IpsMap.Delete(k); err != nil {
						log.Warn("failed to remove entry: %v", err)
					}
				}
			}
			prev = current
		}
	}
}

// ipv4ToBe32 returns a uint32 whose in-memory bytes are in network order,
// which is what a __be32 key in the BPF map expects.
func ipv4ToBe32(ipStr string) (uint32, error) {
	addr, err := netip.ParseAddr(ipStr)
	if err != nil {
		return 0, fmt.Errorf("parse ip %q: %w", ipStr, err)
	}
	if !addr.Is4() {
		return 0, fmt.Errorf("not an IPv4 address: %q", ipStr)
	}
	ip4 := addr.As4()
	return binary.NativeEndian.Uint32(ip4[:]), nil
}

func strKey(s string) network_bpf.NetworkStrKey {
	var k network_bpf.NetworkStrKey
	for i := 0; i < len(s) && i < len(k.Name)-1; i++ {
		k.Name[i] = int8(s[i])
	}
	return k
}

// be32 returns a uint32 whose in-memory bytes are in network order,
// which is what ip->daddr holds in the BPF program.
func be32(b []byte) uint32 {
	return binary.NativeEndian.Uint32(b)
}

func localSubnet() (netB [4]byte, mask net.IPMask, err error) {
	iface, err := net.InterfaceByName("cni0")
	if err != nil {
		return
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() == nil {
			continue
		}
		copy(netB[:], ipn.IP.To4().Mask(ipn.Mask))
		return netB, ipn.Mask, nil
	}
	return netB, nil, fmt.Errorf("no IPv4 address on cni0")
}

func setupMaps(objs *network_bpf.NetworkObjects, podCIDR, wgIface string) error {
	if podCIDR == "" {
		podCIDR = "10.42.0.0/16" // k3s default
	}
	prefix, err := netip.ParsePrefix(podCIDR)
	if err != nil {
		return fmt.Errorf("parse pod cidr: %w", err)
	}
	pn := prefix.Masked().Addr().As4()
	pm := net.CIDRMask(prefix.Bits(), 32)

	ln, lm, err := localSubnet()
	if err != nil {
		return err
	}

	wg, err := net.InterfaceByName(wgIface)
	if err != nil {
		return fmt.Errorf("find %s: %w", wgIface, err)
	}

	puts := []struct {
		name string
		val  uint32
	}{
		{"net", be32(pn[:])},
		{"mask", be32(pm)},
		{"lnet", be32(ln[:])},
		{"lmask", be32(lm)},
	}
	for _, p := range puts {
		if err := objs.NetInfo.Put(strKey(p.name), p.val); err != nil {
			return fmt.Errorf("put %s: %w", p.name, err)
		}
	}
	// ifindex is a plain host-order u32
	if err := objs.WgInfo.Put(strKey("wg_index"), uint32(wg.Index)); err != nil {
		return fmt.Errorf("put wg_index: %w", err)
	}
	return nil
}

func main() {

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var conf wireguard.Conf
	privkey, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		log.Fatal(err)
	}
	k8sClient, err := dK8s.NewClient()
	if err != nil {
		log.Fatal(err)
	}
	if err := dK8s.UpdateSecret(k8sClient, nil, &privkey); err != nil {
		log.Fatal(err)
	}
	time.Sleep(time.Duration(rand.IntN(30)) * time.Second)

	port, err := strconv.Atoi(os.Getenv("WG_PORT"))
	if err != nil {
		port = 51820 // default; err is intentionally not fatal
	}
	conf.Port = port
	conf.PrivateKey = privkey

	conf.Peers, err = dK8s.GetPeers(k8sClient)
	if err != nil {
		log.Fatal(fmt.Sprintf("failed to get peers: %v", err))
	}
	wgClient, err := wireguard.NewClient(conf)
	if err != nil {
		log.Fatal(fmt.Sprintf("failed to make a new config: %s", err))
	}
	defer wgClient.Close()
	IPTables.DisableRPFilter("cni0", "dalgona_wg0")
	if err := IPTables.EnsureForwardRules("dalgona_wg0"); err != nil {
		log.Fatal("failed to install forward rules: %v", err)
	}
	defer IPTables.RemoveForwardRules("dalgona_wg0")

	// kube-proxy and kube-router rewrite FORWARD periodically, so re-check
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				IPTables.DisableRPFilter("cni0", "dalgona_wg0")
				if err := IPTables.EnsureForwardRules("dalgona_wg0"); err != nil {
					log.Warn("failed to re-ensure forward rules: %v", err)
				}
			}
		}
	}()

	var confMu sync.RWMutex
	go ReloadKeys(k8sClient, &conf, &confMu, wgClient)
	go func() {
		RotateKeys(&conf, wgClient)
	}()
	//startPeriodicTask(ctx, 2*time.Second, k8sClient, &conf, &confMu, wgClient)

	// load the BPF objects so IpsMap actually exists
	if err := rlimit.RemoveMemlock(); err != nil {
		log.Fatal("failed to remove memory lock %v", err)
	}
	var objs network_bpf.NetworkObjects
	if err := network_bpf.LoadNetworkObjects(&objs, nil); err != nil {
		log.Fatal("failed to load objects: %v", err)
	}
	defer objs.Close()
	if err := setupMaps(&objs, os.Getenv("POD_CIDR"), "dalgona_wg0"); err != nil {
		log.Fatal("failed to set up maps: %v", err)
	}

	// ADDED: attach the program this process loaded
	cni, err := net.InterfaceByName("cni0")
	if err != nil {
		log.Fatal(err)
	}
	l, err := link.AttachTCX(link.TCXOptions{
		Interface: cni.Index,
		Program:   objs.ToWg,
		Attach:    ebpf.AttachTCXIngress,
	})
	if err != nil {
		log.Fatal("failed to attach: %v", err)
	}
	defer l.Close()
	go func() {
		for {
			time.Sleep(time.Duration(time.Millisecond * 100))
			metrics.UpdateMetricsSecret(k8sClient, &objs)
			log.Info("sleeping for 0.1 seconds")
		}
	}()

	GetPodIPs(ctx, k8sClient, &objs.NetworkMaps)
}
