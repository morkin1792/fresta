# Sends the devices on this phone's hotspot through the VPN, for which Android has
# no way of its own. RootShare.kt feeds this to a root shell, then lines such as
# "up tun0 wlan1". When the app ends, however it does, the shell ends, and takes
# everything back.
#
# All is kept apart from what Android has: chains called fresta_..., the routing
# table 7771, and rules with the priority 17891, which comes before the ones that
# send a hotspot to the network the phone is on.
down() {
  while ip rule del pref 17891; do :; done
  ip route flush table 7771
  for c in "iptables -w 5" "ip6tables -w 5"; do $c -D FORWARD -j fresta_fwd; $c -F fresta_fwd; $c -X fresta_fwd; done
  for c in INPUT OUTPUT; do ip6tables -w 5 -D $c -j fresta_$c; ip6tables -w 5 -F fresta_$c; ip6tables -w 5 -X fresta_$c; done
  iptables -w 5 -t nat -D PREROUTING -j fresta_pre; iptables -w 5 -t nat -F fresta_pre; iptables -w 5 -t nat -X fresta_pre
  [ -z "$fwd" ] || echo $fwd >/proc/sys/net/ipv4/ip_forward
  fwd=
} 2>/dev/null
# Whether the phone has no IPv6 at all, and so nothing to keep back.
no6() { [ ! -e /proc/net/if_inet6 ]; }
# up TUNNEL HOTSPOT...
# The devices keep their own addresses in the tunnel, by which the app tells them apart.
up() {
  down
  t=$1; shift
  [ $# -gt 0 ] || return 0
  fwd=$(cat /proc/sys/net/ipv4/ip_forward)
  iptables -w 5 -N fresta_fwd && iptables -w 5 -I FORWARD -j fresta_fwd &&
  iptables -w 5 -t nat -N fresta_pre && iptables -w 5 -t nat -I PREROUTING -j fresta_pre &&
  ip route add default dev $t table 7771 &&
  ip rule add iif $t lookup main pref 17891 || return 1
  # The tunnel has no IPv6, and Android may give hotspot devices some of the network's.
  { ip6tables -w 5 -N fresta_fwd && ip6tables -w 5 -I FORWARD -j fresta_fwd &&
    ip6tables -w 5 -N fresta_INPUT && ip6tables -w 5 -I INPUT -j fresta_INPUT &&
    ip6tables -w 5 -N fresta_OUTPUT && ip6tables -w 5 -I OUTPUT -j fresta_OUTPUT; } || no6 || return 1
  for i; do
    ip rule add iif $i lookup 7771 pref 17891 &&
    iptables -w 5 -A fresta_fwd -i $i -o $t -j ACCEPT &&
    iptables -w 5 -A fresta_fwd -i $t -o $i -j ACCEPT &&
    iptables -w 5 -A fresta_fwd -i $i -j DROP &&
    iptables -w 5 -t nat -A fresta_pre -i $i -p udp --dport 53 -j DNAT --to-destination 1.1.1.1 &&
    iptables -w 5 -t nat -A fresta_pre -i $i -p tcp --dport 53 -j DNAT --to-destination 1.1.1.1 || return 1
    # Nor may they ask the phone itself for names by IPv6, or be told that there is IPv6
    # here: newer Androids pass some of it on where FORWARD does not see it.
    { ip6tables -w 5 -A fresta_fwd -i $i -j DROP &&
      ip6tables -w 5 -A fresta_INPUT -i $i -p udp --dport 53 -j DROP &&
      ip6tables -w 5 -A fresta_INPUT -i $i -p tcp --dport 53 -j DROP &&
      ip6tables -w 5 -A fresta_OUTPUT -o $i -p icmpv6 --icmpv6-type router-advertisement -j DROP; } || no6 || return 1
  done
  echo 1 >/proc/sys/net/ipv4/ip_forward
}
trap down EXIT
