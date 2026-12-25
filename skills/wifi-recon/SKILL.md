---
name: wifi-recon
description: "Invoke this skill before running any Wi-Fi auditing tool (airmon-ng, airodump-ng, aireplay-ng, aircrack-ng, wash, reaver, hcxdumptool/hcxtools, iw). Covers the hard authorization gate (own/written-authorized network only, confirmed in this task), the expected manual-approval friction from the risk policy, the single-NIC monitor-mode/managed-mode restore discipline, the recommended targeted capture flow, and how to report findings (WPS exposure, password strength) instead of running an open-ended attack."
---

# wifi-recon: Wi-Fi network auditing under hard scope gates

This skill governs the 802.11 toolchain installed in the container: `airmon-ng`,
`airodump-ng`, `aireplay-ng`, `aircrack-ng`, `wash`, `reaver`,
`hcxdumptool`/`hcxtools`, `iw`. These tools put the machine's wireless NIC into
monitor mode and can inject/deauth frames over the air — unlike the rest of
ARTEX's toolchain, their "target" is physically reachable by every device
nearby, not just the one in scope. Read this before the first invocation of
any of them.

## 1. Authorization gate — no exceptions

Wi-Fi auditing may run **only** against a network that the human operator has
explicitly and recently confirmed, inside this task/conversation, is their own
network or one they hold written authorization to test — identified by a
specific SSID/BSSID the operator names.

- **Never** scan broadly and pick whichever AP looks interesting. `airodump-ng`
  without a filter will show every neighbor's network; that is reconnaissance
  on third parties you are not authorized to touch, and it stops here.
- **Never** act against a BSSID/SSID the operator has not named as theirs in
  this task, even if it looks like a plausible guess ("probably the one named
  after them", "likely their router model"). A plausible guess is still an
  unauthorized target.
- If the task does not contain an explicit, specific confirmation from the
  operator naming the network ("yes, test my home Wi-Fi, SSID is X, BSSID is
  Y" or equivalent written authorization), **do not run any tool in this
  skill**. Stop and ask the operator to confirm the exact network first. A
  prior authorization from a different task or a different memory note does
  not carry over — confirm it fresh, in this task.
- Once confirmed, keep every subsequent command scoped to that BSSID/channel
  (`--bssid`, `-c <channel>` on `airodump-ng`/`aireplay-ng`). Never broaden
  scope mid-task because "it would be easy to also check the neighbor's AP."

## 2. Expect manual approval on every call — do not work around it

The risk policy (`intercept/risk.go`) flags `airmon-ng`, `airodump-ng`,
`aireplay-ng`, `aircrack-ng`, `wash`, `reaver`, and `hcxdumptool` as
medium/high risk, which routes each call through manual operator approval.
This is intentional, not a bug: these tools touch the host's only network
interface and transmit over the air.

- Wait for approval on each gated call. Do not try to dodge the gate by piping
  through a wrapper script, renaming the binary, calling it via a different
  shell invocation, or any other rephrasing — see `third-party-code-review`'s
  "best-effort tripwire" framing: the same discipline applies here even on
  calls the gate happens not to catch.
- If a call is rejected, that is the operator declining that specific action.
  Do not retry it a different way; ask what they want instead.

## 3. Single NIC — always restore managed mode

The container has exactly one wireless NIC. Putting it into monitor mode
(`airmon-ng start <iface>`) takes the host's Wi-Fi internet connection down
until it is back in managed mode. Treat this as a loan, not a purchase:

- Before starting: note the interface name and that it is currently managed
  (`iw dev`, `airmon-ng`).
- After the capture/test work is done, **always** run
  `airmon-ng stop <mon-iface>` (and, if `airmon-ng start` killed network
  services via `airmon-ng check kill`, there is nothing further to restart —
  NetworkManager/wpa_supplicant will reclaim the interface once it's back in
  managed mode; verify with `iw dev` / `ip link` that the interface is managed
  again).
- This restore step is mandatory **even if the task fails, errors out, gets
  interrupted, or the operator rejects a later approval**. Never leave the
  session with the NIC stuck in monitor mode. If anything goes wrong mid-task,
  the next action is to stop monitor mode, not to keep debugging with the
  network down.
- Do not start monitor mode "just to look around" before authorization is
  confirmed (see Section 1) — there is no legitimate reason to drop the host's
  connectivity for a network that isn't yet confirmed in scope.

## 4. Recommended flow (targeted, never an open scan-and-attack)

1. Confirm authorization and get the exact SSID/BSSID from the operator
   (Section 1). Do not proceed without it.
2. `airmon-ng check kill` — stop processes that would interfere with monitor
   mode.
3. `airmon-ng start <iface>` — enter monitor mode. Note the resulting monitor
   interface name (often `<iface>mon`).
4. `airodump-ng <mon-iface>` briefly, to find the authorized network's exact
   channel and confirm its BSSID matches what the operator gave you. This is
   identification of the one named network, not a general-area survey —
   narrow to the named BSSID/channel as soon as you see it.
5. Targeted capture: `airodump-ng --bssid <BSSID> -c <channel> -w <outfile>
   <mon-iface>`, scoped to that BSSID and channel only.
   - If a handshake does not appear passively within a reasonable wait, a
     *brief, targeted* deauth against that specific BSSID/client
     (`aireplay-ng --deauth <n> -a <BSSID> [-c <client-mac>] <mon-iface>`) is
     acceptable **only** to force the authorized network's own handshake —
     never deauth a network or client you haven't confirmed belongs to the
     authorized AP, and never run deauth as a generic opener before you've
     identified the target.
6. Evaluate:
   - `wash -i <mon-iface>` (or from the capture) to check whether WPS is
     enabled on the authorized AP. WPS enabled is itself a finding — it does
     not require a successful `reaver` run to be reportable, though `reaver`
     can be used against the confirmed, authorized BSSID if the operator wants
     the PIN attack carried through.
   - `aircrack-ng -w <wordlist> -b <BSSID> <capture-file>` against the
     captured handshake with a common/provided wordlist, to assess password
     strength. This is a strength check, not a guarantee of cracking — a
     negative result ("didn't crack with this wordlist in this time") is a
     valid and useful outcome, not a failure to retry indefinitely.
7. `airmon-ng stop <mon-iface>` — always, per Section 3.

Do not substitute a broad `airodump-ng` scan + deauth against "whatever comes
up" for this flow. Every step after identification must stay pinned to the
one authorized BSSID and channel.

## 5. What to report

Produce an objective finding plus a practical recommendation, not an
unresolved "attack in progress":

- **WPS**: enabled or disabled (per `wash`). If enabled, recommend disabling
  it on the router — this is a finding on its own regardless of whether a PIN
  attack was run.
- **Password strength**: did the captured handshake crack against the
  wordlist used, and if so, in how long (or: did not crack within the time
  spent, with the wordlist named)? Recommend a longer/more random passphrase
  (and WPA3 if the hardware supports it) when weak or crackable.
- **Scope actually tested**: the exact SSID/BSSID, channel, duration, and
  tools used, so the operator can verify you stayed within the authorized
  network.
- **Confirmation the NIC was restored** to managed mode at the end.

Never hand back a result that is just "ran aireplay-ng against the AP" with
no conclusion — the deliverable is the WPS/password-strength finding and the
fix recommendation, not the act of running a tool.

## Never

- Run any tool in this skill against a BSSID/SSID the operator has not
  explicitly confirmed, in this task, as their own or written-authorized.
- Scan open-air for arbitrary nearby networks "to see what's there."
- Deauth a client/AP that hasn't been identified as the authorized target.
- Try to route around the manual-approval gate for these tools.
- Leave the wireless interface in monitor mode at the end of the task, on
  error, or after a rejected approval.
