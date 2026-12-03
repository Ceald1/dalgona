// go:build ignore
#include "network.h"
#include <bpf/bpf_helpers.h>

static __always_inline bool is_ip_in_cidr(__be32 ip, __be32 net, __be32 mask) {
  return (ip & mask) == (net & mask);
}

SEC("tc") int to_wg(struct __sk_buff *skb) {
  void *data = (void *)(long)skb->data;
  void *end = (void *)(long)skb->data_end;
  struct ethhdr *eth = data;
  struct iphdr *ip;

  if ((void *)(eth + 1) > end || eth->h_proto != bpf_htons(ETH_P_IP))
    return TC_ACT_OK;
  ip = (void *)(eth + 1);
  if ((void *)(ip + 1) > end)
    return TC_ACT_OK;

  /* skip wg's own UDP so it isn't encrypted twice (ctx_is_wireguard) */
  if (ip->protocol == IPPROTO_UDP) {
    if (ip->ihl < 5)
      return TC_ACT_OK;
    struct udphdr *udp = (void *)ip + ip->ihl * 4;
    if ((void *)(udp + 1) > end)
      return TC_ACT_OK;
    if (udp->dest == bpf_htons(WG_PORT) && udp->source == udp->dest)
      return TC_ACT_OK;
  }

  __be32 *net_be = bpf_map_lookup_elem(&net_info, &NET);
  __be32 *mask_be = bpf_map_lookup_elem(&net_info, &MASK);
  __be32 *lnet = bpf_map_lookup_elem(&net_info, &LNET);
  __be32 *lmask = bpf_map_lookup_elem(&net_info, &LMASK);
  if (!net_be || !mask_be) /* <-- this is what's missing */
    return TC_ACT_OK;

  if (!lnet || !lmask)
    return TC_ACT_OK; /* maps not ready: don't intercept */
  if (!is_ip_in_cidr(ip->daddr, *net_be, *mask_be)) {
    return TC_ACT_OK;
  }
  if (is_ip_in_cidr(ip->daddr, *lnet, *lmask)) /* this node's own subnet */
    return TC_ACT_OK;

  __u32 *wg_ifindex = bpf_map_lookup_elem(&wg_info, &WGI);
  if (!wg_ifindex) {
    return TC_ACT_OK;
  }
  // update the metrics

  __u64 now = bpf_ktime_get_ns();
  __u64 *last_ts =
      bpf_map_lookup_elem(&metrics_packets_per_second, &TIME_ELAPSED_KEY);
  __u64 *num_packets =
      bpf_map_lookup_elem(&metrics_packets_per_second, &NUM_PACKETS_KEY);

  if (!last_ts || !num_packets) {
    __u64 init_packets = 1;
    bpf_map_update_elem(&metrics_packets_per_second, &TIME_ELAPSED_KEY, &now,
                        BPF_ANY);
    bpf_map_update_elem(&metrics_packets_per_second, &NUM_PACKETS_KEY,
                        &init_packets, BPF_ANY);
  } else if (now - *last_ts >= ONE_SEC_NS) {
    *last_ts = now;
    *num_packets = 1;
  } else {
    *num_packets = *num_packets + 1;
    bpf_map_update_elem(&metrics_packets_per_second, &NUM_PACKETS_KEY,
                        num_packets, BPF_ANY);
    // __sync_fetch_and_add(num_packets, 1);
  }

  //  __u64 *time_elapsed =
  //      bpf_map_lookup_elem(&metrics_packets_per_second, &TIME_ELAPSED_KEY);
  //  __u64 now = bpf_ktime_get_ns();
  //  bpf_map_update_elem(&metrics_packets_per_second, &TIME_ELAPSED_KEY, &now,
  //                      BPF_ANY);
  //  if (time_elapsed) {
  //    if (now - *time_elapsed >= ONE_SEC_NS) {
  //      __u64 num_packets = 1;
  //      bpf_map_update_elem(&metrics_packets_per_second, &NUM_PACKETS_KEY,
  //                          &num_packets, BPF_ANY);
  //    } else {
  //      __u64 *num_packets =
  //          bpf_map_lookup_elem(&metrics_packets_per_second,
  //          &NUM_PACKETS_KEY);
  //      num_packets = num_packets + 1;
  //      bpf_map_update_elem(&metrics_packets_per_second, &NUM_PACKETS_KEY,
  //                          &num_packets, BPF_ANY);
  //    }
  //  } else {
  //    __u64 num_packets = 1;
  //    bpf_map_update_elem(&metrics_packets_per_second, &NUM_PACKETS_KEY,
  //                        &num_packets, BPF_ANY);
  //  }

  // if (bpf_skb_adjust_room(skb, -(int)sizeof(struct ethhdr), BPF_ADJ_ROOM_MAC,
  //                         0) < 0)
  //   return TC_ACT_SHOT;
  return bpf_redirect(*wg_ifindex, 0);
}
