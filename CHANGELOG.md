# Changelog

All notable changes to this project are documented here. Version numbers follow
the release tags on GitHub.

## v1.0.5 - 2026-12-12

- `-gw` without `-iface` now selects a single interface (the one whose on-link
  prefix contains the gateway, falling back to the default-route interface) and
  clears any other default routes.
- Suppress DHCP/RA default routes on the other networkd interfaces via
  `90-ipconfig-noroute.conf`.
- Apply runtime routes with `onlink` only after networkd has settled, removing
  races with asynchronous `networkctl reconfigure`.
- Remove the fixed gateway metric so older static routes can no longer outrank
  the configured gateway.
- Migrate the legacy `/etc/netplan/99-lan-gateway.yaml` with a backup.
- Persist DNS/gateway through systemd-networkd, NetworkManager and OpenWrt;
  revert gateway overrides on links that lose gateway ownership while keeping
  their DNS overrides.
- Deduplicate DNS sources in the report output.

## v1.0.4 - 2026-12-11

- Apply gateway/DNS/DHCP to all usable interfaces when `-iface` is omitted.
- Support the `-dns -gw` shorthand without an `-iface`.

## v1.0.3 - 2026-12-09

- When `-iface` is omitted, `-gw` and `-dns` change all interfaces instead of
  only the auto-detected one.

## v1.0.2 - 2026-12-09

- Add `-dhcp` to obtain IP, gateway and DNS via DHCP, with fallback to the
  previous values on failure.

## v1.0.1 - 2026-12-08

- Add `DESIGN.md` and `AGENT.md`.
- Clarify that `-ip`, `-gw` and `-dns` may be combined in any order.

## v1.0.0 - 2026-12-08

- Initial release: report IP addresses, default gateway, DNS servers, DNS
  manager, and whether each value came from DHCP or static configuration.
