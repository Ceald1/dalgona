package networking

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"charm.land/log/v2"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
)

var (
	tagIn  = []byte("dalgona-fwd-in")
	tagOut = []byte("dalgona-fwd-out")
)

func ifname(s string) []byte {
	return []byte(s)
	// b := make([]byte, 16) // IFNAMSIZ
	// copy(b, s+"\x00")
	// return b
}

func acceptOn(t *nftables.Table, ch *nftables.Chain, key expr.MetaKey, iface string, tag []byte) *nftables.Rule {
	return &nftables.Rule{
		Table:    t,
		Chain:    ch,
		UserData: tag, // lets us recognise our own rules later
		Exprs: []expr.Any{
			&expr.Meta{Key: key, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname(iface)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		},
	}
}

func isOurs(r *nftables.Rule) bool {
	return string(r.UserData) == string(tagIn) || string(r.UserData) == string(tagOut)
}

func filterForward() (*nftables.Table, *nftables.Chain) {
	t := &nftables.Table{Family: nftables.TableFamilyIPv4, Name: "filter"}
	return t, &nftables.Chain{Name: "FORWARD", Table: t}
}

// EnsureForwardRules keeps "-i iface -j ACCEPT" and "-o iface -j ACCEPT" as the
// first two rules of ip filter FORWARD. Unlike InsertUnique it moves them back
// to the top if kube-router pushed them down, so call it periodically.
func EnsureForwardRules(iface string) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t, ch := filterForward()
	rules, err := c.GetRules(t, ch)
	if err != nil {
		return fmt.Errorf("list FORWARD (is the node on iptables-nft?): %w", err)
	}

	// already first and second? nothing to do
	if len(rules) >= 2 &&
		string(rules[0].UserData) == string(tagIn) &&
		string(rules[1].UserData) == string(tagOut) {
		return nil
	}

	for _, r := range rules {
		if isOurs(r) {
			if err := c.DelRule(r); err != nil {
				return err
			}
		}
	}
	// InsertRule puts a rule at the head of the chain, so insert "out" first
	c.InsertRule(acceptOn(t, ch, expr.MetaKeyOIFNAME, iface, tagOut))
	c.InsertRule(acceptOn(t, ch, expr.MetaKeyIIFNAME, iface, tagIn))
	return c.Flush()
}

func RemoveForwardRules(iface string) {
	c, err := nftables.New()
	if err != nil {
		log.Warnf("nftables cleanup: %v", err)
		return
	}
	t, ch := filterForward()
	rules, err := c.GetRules(t, ch)
	if err != nil {
		log.Warnf("nftables cleanup: %v", err)
		return
	}
	for _, r := range rules {
		if isOurs(r) {
			if err := c.DelRule(r); err != nil {
				log.Warnf("failed to remove rule: %v", err)
			}
		}
	}
	if err := c.Flush(); err != nil {
		log.Warnf("nftables cleanup flush: %v", err)
	}
}

// DisableRPFilter also sets all/default and ip_forward, which the manual
// commands needed too. Call it again if the interface gets recreated.
func DisableRPFilter(ifaces ...string) {
	var errs []string
	set := func(path, val string) {
		if err := os.WriteFile("/proc/sys/"+path, []byte(val), 0644); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", path, err))
		}
	}
	set("net/ipv4/ip_forward", "1")
	set("net/ipv4/conf/all/rp_filter", "0")
	set("net/ipv4/conf/default/rp_filter", "0")
	for _, i := range ifaces {
		set("net/ipv4/conf/"+i+"/rp_filter", "0")
	}
	if len(errs) > 0 {
		log.Warnf("sysctl: %v", errors.New(strings.Join(errs, "; ")))
	}
}

//package networking
//
//import (
//	"fmt"
//	"os"
//
//	"charm.land/log/v2"
//	"github.com/coreos/go-iptables/iptables"
//)
//
//func ForwardRules(iface string) [][]string {
//	return [][]string{
//		{"-i", iface, "-j", "ACCEPT"},
//		{"-o", iface, "-j", "ACCEPT"},
//	}
//}
//
//// Inserts at the top of FORWARD only if the rule isn't already present.
//func EnsureForwardRules(iface string) error {
//	ipt, err := iptables.New()
//	if err != nil {
//		return err
//	}
//	rules := [][]string{
//		{"-i", iface, "-j", "ACCEPT"},
//		{"-o", iface, "-j", "ACCEPT"},
//	}
//	for _, rule := range rules {
//		// InsertUnique inserts at position 1 only if the rule does not already exist
//		if err := ipt.InsertUnique("filter", "FORWARD", 1, rule...); err != nil {
//			return fmt.Errorf("insert rule %v: %w", rule, err)
//		}
//	}
//	//for _, r := range ForwardRules(iface) {
//	//	if err := ipt.InsertUnique("filter", "FORWARD", 1, r...); err != nil {
//	//		return fmt.Errorf("insert %v: %w", r, err)
//	//	}
//	//} // TODO: need to add sudo iptables -I FORWARD 1 -i dalgona_wg0 -j ACCEPT && sudo iptables -I FORWARD 1 -o dalgona_wg0 -j ACCEPT
//	return nil
//}
//
//func RemoveForwardRules(iface string) {
//	ipt, err := iptables.New()
//	if err != nil {
//		log.Warn("iptables cleanup: %v", err)
//		return
//	}
//	for _, r := range ForwardRules(iface) {
//		if err := ipt.DeleteIfExists("filter", "FORWARD", r...); err != nil {
//			log.Warn("failed to remove %v: %v", r, err)
//		}
//	}
//}
//
//func DisableRPFilter(ifaces ...string) {
//	for _, i := range ifaces {
//		p := "/proc/sys/net/ipv4/conf/" + i + "/rp_filter"
//		if err := os.WriteFile(p, []byte("0"), 0644); err != nil {
//			log.Warn("rp_filter %s: %v", i, err)
//		}
//	}
//}
