package networking

import (
	"fmt"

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
	for _, r := range ForwardRules(iface) {
		if err := ipt.InsertUnique("filter", "FORWARD", 1, r...); err != nil {
			return fmt.Errorf("insert %v: %w", r, err)
		}
	}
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
