package networking

import (
	"fmt"
	"os"

	"charm.land/log/v2"
	"github.com/coreos/go-iptables/iptables"
)

func ForwardRules(iface string) [][]string {
	return [][]string{
		{"-i", iface, "-j", "ACCEPT"},
		{"-o", iface, "-j", "ACCEPT"},
	}
}

// Inserts at the top of FORWARD only if the rule isn't already present.
func EnsureForwardRules(iface string) error {
	ipt, err := iptables.New()
	if err != nil {
		return err
	}
	rules := [][]string{
		{"-i", iface, "-j", "ACCEPT"},
		{"-o", iface, "-j", "ACCEPT"},
	}
	for _, rule := range rules {
		// InsertUnique inserts at position 1 only if the rule does not already exist
		if err := ipt.InsertUnique("filter", "FORWARD", 1, rule...); err != nil {
			return fmt.Errorf("insert rule %v: %w", rule, err)
		}
	}
	//for _, r := range ForwardRules(iface) {
	//	if err := ipt.InsertUnique("filter", "FORWARD", 1, r...); err != nil {
	//		return fmt.Errorf("insert %v: %w", r, err)
	//	}
	//} // TODO: need to add sudo iptables -I FORWARD 1 -i dalgona_wg0 -j ACCEPT && sudo iptables -I FORWARD 1 -o dalgona_wg0 -j ACCEPT
	return nil
}

func RemoveForwardRules(iface string) {
	ipt, err := iptables.New()
	if err != nil {
		log.Warn("iptables cleanup: %v", err)
		return
	}
	for _, r := range ForwardRules(iface) {
		if err := ipt.DeleteIfExists("filter", "FORWARD", r...); err != nil {
			log.Warn("failed to remove %v: %v", r, err)
		}
	}
}

func DisableRPFilter(ifaces ...string) {
	for _, i := range ifaces {
		p := "/proc/sys/net/ipv4/conf/" + i + "/rp_filter"
		if err := os.WriteFile(p, []byte("0"), 0644); err != nil {
			log.Warn("rp_filter %s: %v", i, err)
		}
	}
}
