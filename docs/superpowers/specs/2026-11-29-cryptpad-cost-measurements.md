# CryptPad cost measurements: peak RAM and the D7 export interval

Status: measured on 29 Nov 2026 (UTC) on one host, with synthetic data. This closes the D7 gate in
[the whole-drive E2E decisions](2026-11-28-whole-drive-e2e-decisions.md) and records the peak-load
memory figure that `docs/VAULT-INTEGRATION.md` lists under production qualification.

## Answers

### Peak RAM: pass

The highest relay-plus-gateway working set in any of 36 runs was **849 MiB**: 10 DOCX documents
with 2 editors each, every editor typing. Euro-Office used 2,219 MiB idle on 27 Nov, so the
CryptPad services saved at least **1,370 MiB** at their peak. The pass mark was 1,024 MiB. No
run had an OOM kill. Adding KyDrive, the highest stack peak was 893 MiB, against 2,239 MiB for
Euro-Office plus KyDrive idle. KyDrive here is the Go test process, which also holds the witness.

| Load | Open documents | Relay + gateway peak, median (range), MiB |
|---|---:|---:|
| 1 DOCX editor | 1 | 481 (478–511) |
| 5 editors, one DOCX / XLSX / PPTX | 1 | 498 / 494 / 495 |
| 20 editors, one DOCX | 1 | 566 (565–595) |
| 10 DOCX documents × 2 editors | 10 | 817 (789–849) |
| 20 DOCX documents × 1 editor | 20 | 829 (820–830) |

The last three rows are `limit spread` runs: that much typing goes past the relay-check limit
(see "Other findings"). With the product limit, the sockets closed and memory stayed lower.

Relay memory follows **open documents**, not editors. It was about 458 MiB with one document,
about 720–780 MiB with 10 and about 790 MiB with 20. The 10-document run with the product limit,
where every socket closed within seconds, still held 716 MiB. Typing traffic grows the relay's
history on disk, not its memory. The slope flattened between 10 and 20 documents. Beyond 20 it is
**unproven**, and the relay's Compose limit is 2 GiB.

### Recommended N: 1 minute

**Clients export each open document automatically every 1 minute.** The loss after a server
restore is then at most one minute. N = 1 was chosen because exporting cost almost nothing at any
interval: the measured costs below did not separate between N = 1, 2 and 5 except where they scale
with the number of exports. Two conditions belong with it (see "What N costs").

Per export of the 35.5 KiB `edit.docx` fixture (51 exports across 9 runs):

| Cost | Per export |
|---|---|
| Ciphertext stored in KyDrive | 40.6 KiB, which scales with document size |
| KyDrive requests | about 4 signed vault requests (24.9, 23.2 and 22.1 non-relay requests per minute at N = 1, 2 and 5, against 21.0 without export) |
| KyDrive CPU | below noise: 2.5–2.9 CPU-s per minute at every N and without export |
| Relay and gateway | none measurable: relay 1.8 CPU-s per minute at every N, no checkpoint uploads, history growth unchanged at 75 MiB per hour |
| Exporting browser | 0.49 CPU-s median (1.0–1.5 s for a session's first export), 0.36–0.46 s to the saved revision, and a transient +350 to +650 MiB PSS (1,300–1,670 MiB peak, against 950–1,070 for its peers) |

### What N costs per 100 active editors

The worst case is 100 open documents, one per editor, all changing. Each line scales with the
number of exports, so it is 1/N of the N = 1 figure.

| N | Exports per hour | Export requests to KyDrive per minute | Stored per hour, 40.6 KiB document | Stored per hour, 1 MiB document | Client CPU for exports | Loss after restore |
|---:|---:|---:|---:|---:|---:|---:|
| 1 | 6,000 | about 400 | 238 MiB | 5.9 GiB | 0.82 cores total | ≤ 1 min |
| 2 | 3,000 | about 200 | 119 MiB | 2.9 GiB | 0.41 cores | ≤ 2 min |
| 5 | 1,200 | about 80 | 48 MiB | 1.2 GiB | 0.16 cores | ≤ 5 min |

For scale, the same 100 editors, typing as in this test, write about 1.5 GiB per hour of CryptPad
history (15 MiB per editor-hour). Their lease renewals alone, every 25 seconds, make 240 signed
vault requests per minute.

Two conditions come with N = 1:

1. **Thin automatic revisions.** Each export is a new signed revision, kept until a member purges
   it, and it counts against quota. At N = 1, a document edited for an hour keeps 60 revisions.
   The timer should skip a document unchanged since its last export. Automatic revisions need a
   thinning rule, for example keeping the last hour plus one per day, before production. At any N
   without thinning, storage grows by 60/N × document size per editing hour. That is the only
   reason here to pick a larger N.
2. **Budget the per-IP vault limit.** KyDrive allows 240 signed vault requests per minute per
   source IP (`vault.go`). Renewals alone reach it at about 100 editors behind one address. N = 1
   adds about 4 requests per document per minute, so one office NAT holds about 37 editors at
   N = 1, 54 at N = 2 and 75 at N = 5. This limit needs raising, or an office allowance, at any N.
   It is a finding for the KyDrive owner; this PR does not change it.

The editor's own export timer is not built (willowbank). These runs clicked **Save encrypted
Office revision** on a schedule instead.

### Other findings

- **The relay-check limit caps one gateway at about 5 continuous typists per document.** Each room
  message costs KyDrive one relay check on the way in, one for the relay's ACK and one per copy
  delivered. For n editors in a document, each sending r messages a second, that is
  r × n × (n + 1) checks a second. It matched every run within 3%, with renewals and pings making up the rest: 368, 5,432 and 75,693 per minute
  for 1, 5 and 20 DOCX editors. CryptPad Office sent one message per DOCX keystroke (3 per
  second) and one per XLSX or PPTX change. KyDrive allows 6,000 relay checks per minute per
  source IP, and a gateway is one source. So one gateway serves about 5 continuous typists in one
  document, or 16 single-editor documents. In the `docx-20` and `docx-10x2` runs with the product
  limit, KyDrive refused checks once 6,000 had passed (`ErrDenied`, not 429), and the gateway
  closed every socket within seconds. The `limit spread` runs show the cost past the limit.
- **Authorization is the main server CPU.** At 20 editors on one DOCX (past the limit), the
  gateway used 31 CPU-s per minute and KyDrive 30, but the relay only 8.3.
- **Browsers carry the weight.** One CryptPad Office editor in Chrome used 850–1,000 MiB PSS.
  CPU grew with the editors it hears: 7 CPU-s per minute alone, 29 with 5 typists, and 70 (1.2
  cores) with 20.
- **CryptPad history grows at about 15 MiB per typing editor-hour** (DOCX; XLSX 10, PPTX 15), and
  nothing trims it. Under 7B that history is disposable after a verified export, so the relay can
  drop each room's history older than its last export. That is a follow-up, not built.

### Unproven

- Euro-Office peak load. It was not measured; its idle figure stands in, which favours Euro-Office.
- More than 20 open documents or 20 editors per run, multi-hour runs, and the relay's memory slope
  past 20 documents.
- Protocol editors stand in for Office editors beyond 3 per run. Their browser cost is not an
  Office editor's, and they write no checkpoints. In documents without an Office editor, the relay
  skips signature verification, so its CPU there is slightly understated.
- Real typing patterns: every editor typed continuously, which is a worst case for rates.
- KyDrive on PostgreSQL, KyDrive as its own server process (its memory here includes the test
  harness), WAN latency, mobile clients and a remote gateway.
- The editor's own export timer, skipping unchanged documents, and revision thinning.
- CPU figures carry noise from other workers' jobs on the same host.

## Raw tables

Generated by `scripts/measure-cryptpad.mjs --summarize` from the 36 result files. Values are
medians, with the range over 3 runs in brackets. Peaks are over the measurement window, except
`cgroup peak`, which covers the container's life. KyDrive peak is the Go test process's RSS,
which varies with garbage collection. The setup high-water mark was up to 230 MiB in every run.
One `docx-5 export 2 min` run is marked unclean because its protocol editor got one relay
`ERROR` when it sent a frame before any arrived to replay. The replay guard was added after the
matrix and was used for the re-run `docx-10x2 (limit spread)`. That profile's first three runs
are superseded: one sent replayed frames to the wrong room. In every recorded run, each Office
editor sent at least 97% of the expected messages through its whole window. The harness now checks
that itself.

### Server memory, MiB (median, range)

| Run | n | Relay + gateway peak | Stack peak | Stack p95 | Relay peak | Relay p95 | Relay cgroup peak | Gateway peak | KyDrive peak | OOM kills |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| docx-10x2 | 3 | 755 (751–758) | 800 (794–801) | 792 (789–795) | 716 (713–719) | 712 (710–712) | 736 (728–746) | 41 (40–42) | 45 (43–46) | 0 |
| docx-10x2 (limit spread) | 3 | 817 (789–849) | 860 (828–893) | 857 (827–890) | 776 (747–800) | 774 (746–796) | 813 (776–846) | 43 (42–50) | 46 (45–46) | 0 |
| docx-1 | 3 | 481 (478–511) | 644 (642–674) | 640 (638–672) | 453 (450–462) | 446 (445–461) | 501 (474–532) | 35 (34–53) | 163 (163–164) | 0 |
| docx-20 | 3 | 507 (505–513) | 552 (550–558) | 549 (547–554) | 465 (463–470) | 463 (461–467) | 488 (480–545) | 44 (44–45) | 46 (46–46) | 0 |
| docx-20 (limit spread) | 3 | 566 (565–595) | 610 (609–638) | 609 (608–637) | 518 (516–523) | 517 (516–522) | 537 (534–575) | 50 (49–73) | 47 (45–47) | 0 |
| docx-20x1 (limit spread) | 3 | 829 (820–830) | 865 (861–871) | 862 (858–869) | 788 (772–789) | 786 (771–787) | 806 (803–820) | 42 (42–48) | 44 (42–46) | 0 |
| docx-5 | 3 | 498 (497–500) | 721 (719–722) | 703 (702–705) | 458 (456–459) | 457 (455–458) | 475 (474–480) | 42 (42–43) | 227 (227–227) | 0 |
| docx-5 export 1 min 660 s | 3 | 505 (501–511) | 675 (668–721) | 542 (541–546) | 463 (460–464) | 460 (457–462) | 508 (481–546) | 44 (43–48) | 179 (167–227) | 0 |
| docx-5 export 2 min 660 s | 3 | 526 (502–531) | 747 (719–752) | 566 (543–570) | 467 (461–468) | 460 (459–463) | 518 (509–534) | 60 (42–64) | 227 (226–227) | 0 |
| docx-5 export 5 min 660 s | 3 | 531 (509–535) | 724 (721–729) | 571 (549–575) | 469 (462–471) | 468 (458–469) | 521 (494–545) | 62 (49–64) | 227 (226–227) | 0 |
| pptx-5 | 3 | 495 (493–496) | 716 (715–716) | 709 (707–712) | 455 (453–456) | 453 (452–453) | 475 (475–475) | 42 (41–43) | 227 (226–227) | 0 |
| xlsx-5 | 3 | 494 (491–495) | 710 (673–714) | 701 (669–707) | 455 (454–456) | 452 (449–453) | 492 (490–493) | 42 (41–42) | 227 (179–227) | 0 |

#### Server CPU seconds per minute of load

| Run | n | Relay | Gateway | KyDrive |
|---|---:|---:|---:|---:|
| docx-10x2 | 3 | 2.5 (2.4–2.5) | 2.0 (2.0–2.0) | 1.7 (1.7–1.8) |
| docx-10x2 (limit spread) | 3 | 7.5 (7.4–8.3) | 6.3 (6.2–7.1) | 5.5 (5.4–5.9) |
| docx-1 | 3 | 0.4 (0.4–0.4) | 0.3 (0.3–0.4) | 0.2 (0.2–0.2) |
| docx-20 | 3 | 0.2 (0.2–0.2) | 0.5 (0.5–0.5) | 0.5 (0.5–0.5) |
| docx-20 (limit spread) | 3 | 8.3 (8.3–8.9) | 31.3 (31.2–33.7) | 30.4 (30.2–33.5) |
| docx-20x1 (limit spread) | 3 | 7.5 (7.2–7.6) | 5.0 (4.7–5.0) | 4.2 (4.0–4.2) |
| docx-5 | 3 | 1.9 (1.9–2.1) | 3.3 (3.2–3.5) | 2.7 (2.6–2.8) |
| docx-5 export 1 min 660 s | 3 | 1.8 (1.7–1.9) | 2.9 (2.8–2.9) | 2.7 (2.5–2.7) |
| docx-5 export 2 min 660 s | 3 | 1.8 (1.7–2.0) | 2.9 (2.8–3.1) | 2.7 (2.5–2.9) |
| docx-5 export 5 min 660 s | 3 | 1.8 (1.7–1.8) | 2.9 (2.7–2.9) | 2.7 (2.4–2.7) |
| pptx-5 | 3 | 0.8 (0.7–0.9) | 1.1 (1.1–1.3) | 0.9 (0.9–1.0) |
| xlsx-5 | 3 | 0.7 (0.7–0.8) | 1.1 (1.1–1.2) | 0.9 (0.9–0.9) |

#### KyDrive request and relay-check rates per minute (limit 6,000 relay checks per IP)

| Run | n | Requests | Peak 60 s requests | Relay checks | Peak 60 s relay checks | Vault API 429s | Refused relay checks |
|---|---:|---:|---:|---:|---:|---:|---:|
| docx-10x2 | 3 | 3186 (3173–3236) | 9250 (9211–9397) | 3107 (3094–3157) | 9180 (9141–9327) | 0 | 29 |
| docx-10x2 (limit spread) | 3 | 10953 (10952–10956) | 10987 (10985–10988) | 10873 (10872–10877) | 10890 (10888–10891) | 0 | 0 |
| docx-1 | 3 | 373 (373–373) | 375 (375–375) | 368 (368–368) | 369 (369–369) | 0 | 0 |
| docx-20 | 3 | 887 (811–899) | 2445 (2220–2485) | 826 (750–838) | 2393 (2166–2431) | 0 | 28 |
| docx-20 (limit spread) | 3 | 75753 (75719–75779) | 75833 (75830–75833) | 75693 (75659–75718) | 75759 (75758–75761) | 0 | 0 |
| docx-20x1 (limit spread) | 3 | 7365 (7364–7366) | 7400 (7399–7400) | 7271 (7271–7273) | 7284 (7283–7284) | 0 | 0 |
| docx-5 | 3 | 5453 (5451–5453) | 5467 (5461–5469) | 5432 (5430–5432) | 5445 (5440–5447) | 0 | 0 |
| docx-5 export 1 min 660 s | 3 | 5473 (5471–5475) | 5494 (5490–5494) | 5448 (5446–5449) | 5467 (5464–5469) | 0 | 0 |
| docx-5 export 2 min 660 s | 3 | 5464 (5461–5465) | 5491 (5484–5492) | 5441 (5438–5441) | 5464 (5456–5466) | 0 | 0 |
| docx-5 export 5 min 660 s | 3 | 5457 (5456–5458) | 5480 (5478–5487) | 5435 (5434–5436) | 5453 (5451–5460) | 0 | 0 |
| pptx-5 | 3 | 1852 (1852–1852) | 1855 (1855–1857) | 1831 (1831–1831) | 1831 (1831–1833) | 0 | 0 |
| xlsx-5 | 3 | 1850 (1850–1851) | 1855 (1855–1859) | 1829 (1829–1830) | 1831 (1831–1834) | 0 | 0 |

#### Bytes stored per hour, MiB

| Run | n | KyDrive revisions | KyDrive checkpoints | KyDrive data dir | CryptPad history | CryptPad blobs |
|---|---:|---:|---:|---:|---:|---:|
| docx-10x2 | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 87.76 (87.48–89.22) | 0.00 (0.00–0.00) |
| docx-10x2 (limit spread) | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 306.97 (306.80–307.13) | 0.00 (0.00–0.00) |
| docx-1 | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 14.96 (14.96–14.96) | 0.00 (0.00–0.00) |
| docx-20 | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 3.08 (2.82–3.14) | 0.00 (0.00–0.00) |
| docx-20 (limit spread) | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 299.74 (299.52–299.83) | 0.00 (0.00–0.00) |
| docx-20x1 (limit spread) | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 307.48 (306.80–307.60) | 0.00 (0.00–0.00) |
| docx-5 | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 74.77 (74.73–74.93) | 0.00 (0.00–0.00) |
| docx-5 export 1 min 660 s | 3 | 2.16 (2.16–2.16) | 0.00 (0.00–0.00) | 2.17 (2.17–2.17) | 75.03 (75.01–75.03) | 0.00 (0.00–0.00) |
| docx-5 export 2 min 660 s | 3 | 1.08 (1.08–1.08) | 0.00 (0.00–0.00) | 1.09 (1.09–1.09) | 74.94 (74.81–74.96) | 0.00 (0.00–0.00) |
| docx-5 export 5 min 660 s | 3 | 0.43 (0.43–0.43) | 0.00 (0.00–0.00) | 0.43 (0.43–0.43) | 74.90 (74.85–74.90) | 0.00 (0.00–0.00) |
| pptx-5 | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 73.18 (72.96–73.70) | 0.00 (0.00–0.00) |
| xlsx-5 | 3 | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 0.00 (0.00–0.00) | 50.24 (50.18–50.24) | 0.00 (0.00–0.00) |

#### Browser cost per real Office editor

| Run | n | Peak PSS MiB | p95 PSS MiB | CPU s per minute | Protocol editors PSS MiB each |
|---|---:|---:|---:|---:|---:|
| docx-10x2 | 3 | 879 (841–913) | 826 (821–867) | 7.4 (6.0–8.1) | 55 (55–56) |
| docx-10x2 (limit spread) | 3 | 926 (855–1003) | 900 (819–911) | 14.0 (12.5–16.2) | 56 (54–58) |
| docx-1 | 3 | 998 (984–1016) | 978 (976–989) | 7.1 (6.4–7.4) | none |
| docx-20 | 3 | 873 (846–975) | 853 (811–945) | 5.8 (5.6–6.4) | 54 (54–56) |
| docx-20 (limit spread) | 3 | 985 (928–1171) | 942 (913–1113) | 69.7 (68.9–73.3) | 56 (56–57) |
| docx-20x1 (limit spread) | 3 | 879 (855–908) | 848 (830–875) | 9.0 (8.6–9.6) | 54 (53–55) |
| docx-5 | 3 | 903 (888–1083) | 872 (858–1017) | 28.7 (26.4–30.3) | 220 (215–245) |
| docx-5 export 1 min 660 s | 3 | 1020 (952–1667) | 1006 (940–1523) | 35.8 (33.5–38.6) | 222 (204–246) |
| docx-5 export 2 min 660 s | 3 | 995 (949–1616) | 985 (940–1470) | 36.9 (32.7–40.6) | 221 (220–249) |
| docx-5 export 5 min 660 s | 3 | 1012 (948–1513) | 1003 (939–1465) | 35.7 (32.8–38.9) | 233 (220–243) |
| pptx-5 | 3 | 868 (845–1024) | 831 (803–936) | 15.9 (15.0–17.9) | 223 (217–229) |
| xlsx-5 | 3 | 846 (828–951) | 810 (801–940) | 12.5 (10.0–12.8) | 219 (219–220) |

#### Traffic and exports

| Run | n | MSG per editor per s | Median frame bytes | Exports | Export ms | Export ciphertext KiB | Exporter CPU s | Clean |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| docx-10x2 | 3 | 3.00 (3.00–3.00) | 1400 (1400–1400) | 0 (0–0) | n/a | n/a | n/a | 0/3 |
| docx-10x2 (limit spread) | 3 | 3.00 (3.00–3.00) | 1400 (1400–1400) | 0 (0–0) | n/a | n/a | n/a | 3/3 |
| docx-1 | 3 | 3.00 (3.00–3.00) | 1400 (1400–1400) | 0 (0–0) | n/a | n/a | n/a | 3/3 |
| docx-20 | 3 | 3.00 (3.00–3.00) | 1404 (1404–1404) | 0 (0–0) | n/a | n/a | n/a | 0/3 |
| docx-20 (limit spread) | 3 | 3.00 (3.00–3.00) | 1404 (1404–1404) | 0 (0–0) | n/a | n/a | n/a | 3/3 |
| docx-20x1 (limit spread) | 3 | 3.00 (3.00–3.00) | 1400 (1396–1400) | 0 (0–0) | n/a | n/a | n/a | 3/3 |
| docx-5 | 3 | 3.00 (3.00–3.00) | 1404 (1400–1404) | 0 (0–0) | n/a | n/a | n/a | 3/3 |
| docx-5 export 1 min 660 s | 3 | 3.00 (3.00–3.00) | 1404 (1404–1404) | 10 (10–10) | 361 (283–495) | 40.6 (40.6–40.6) | 0.49 (0.35–1.48) | 3/3 |
| docx-5 export 2 min 660 s | 3 | 3.00 (3.00–3.00) | 1404 (1400–1404) | 5 (5–5) | 457 (315–533) | 40.6 (40.6–40.6) | 0.71 (0.43–1.27) | 2/3 |
| docx-5 export 5 min 660 s | 3 | 3.00 (3.00–3.00) | 1404 (1404–1404) | 2 (2–2) | 424 (320–571) | 40.6 (40.6–40.6) | 0.66 (0.45–1.47) | 3/3 |
| pptx-5 | 3 | 1.00 (1.00–1.00) | 4220 (4220–4220) | 0 (0–0) | n/a | n/a | n/a | 3/3 |
| xlsx-5 | 3 | 1.00 (1.00–1.00) | 1492 (1492–1492) | 0 (0–0) | n/a | n/a | n/a | 3/3 |

#### Every run

Refused relay checks and closed sockets count from KyDrive start, setup included, where recorded.

| Run | Started | Clean | Relay+gateway peak MiB | Stack peak MiB | Relay checks/min | Refused relay checks | Closed sockets | Exports | Errors |
|---|---|---|---:|---:|---:|---:|---:|---:|---|
| docx-10x2 | 2026-11-29T04:04:45.946Z | no | 758 | 801 | 3157 | n/r | 29 | 0 | – |
| docx-10x2 | 2026-11-29T05:15:16.207Z | no | 755 | 800 | 3094 | 29 | 29 | 0 | – |
| docx-10x2 | 2026-11-29T06:26:01.477Z | no | 751 | 794 | 3107 | 29 | 29 | 0 | – |
| docx-10x2 (limit spread) | 2026-11-29T07:33:25.676Z | yes | 817 | 860 | 10877 | 0 | 0 | 0 | – |
| docx-10x2 (limit spread) | 2026-11-29T07:37:47.644Z | yes | 789 | 828 | 10873 | 0 | 0 | 0 | – |
| docx-10x2 (limit spread) | 2026-11-29T07:42:07.021Z | yes | 849 | 893 | 10872 | 0 | 0 | 0 | – |
| docx-1 | 2026-11-29T03:47:45.780Z | yes | 478 | 642 | 368 | n/r | 0 | 0 | – |
| docx-1 | 2026-11-29T04:58:20.293Z | yes | 481 | 644 | 368 | 0 | 0 | 0 | – |
| docx-1 | 2026-11-29T06:09:06.703Z | yes | 511 | 674 | 368 | 0 | 0 | 0 | – |
| docx-20 | 2026-11-29T03:56:02.632Z | no | 505 | 550 | 838 | n/r | 26 | 0 | – |
| docx-20 | 2026-11-29T05:06:34.000Z | no | 507 | 552 | 750 | 26 | 26 | 0 | – |
| docx-20 | 2026-11-29T06:17:25.138Z | no | 513 | 558 | 826 | 26 | 26 | 0 | – |
| docx-20 (limit spread) | 2026-11-29T04:00:21.977Z | yes | 566 | 609 | 75718 | n/r | 0 | 0 | – |
| docx-20 (limit spread) | 2026-11-29T05:10:57.419Z | yes | 595 | 638 | 75659 | 0 | 0 | 0 | – |
| docx-20 (limit spread) | 2026-11-29T06:21:42.190Z | yes | 565 | 610 | 75693 | 0 | 0 | 0 | – |
| docx-20x1 (limit spread) | 2026-11-29T07:20:00.961Z | yes | 820 | 865 | 7273 | 0 | 0 | 0 | – |
| docx-20x1 (limit spread) | 2026-11-29T07:24:25.648Z | yes | 829 | 871 | 7271 | 0 | 0 | 0 | – |
| docx-20x1 (limit spread) | 2026-11-29T07:28:50.399Z | yes | 830 | 861 | 7271 | 0 | 0 | 0 | – |
| docx-5 | 2026-11-29T03:51:46.901Z | yes | 500 | 721 | 5432 | n/r | 0 | 0 | – |
| docx-5 | 2026-11-29T05:02:20.589Z | yes | 497 | 722 | 5430 | 0 | 0 | 0 | – |
| docx-5 | 2026-11-29T06:13:08.655Z | yes | 498 | 719 | 5432 | 0 | 0 | 0 | – |
| docx-5 export 1 min 660 s | 2026-11-29T04:21:47.073Z | yes | 501 | 675 | 5448 | 0 | 0 | 10 | – |
| docx-5 export 1 min 660 s | 2026-11-29T05:32:22.536Z | yes | 511 | 668 | 5449 | 0 | 0 | 10 | – |
| docx-5 export 1 min 660 s | 2026-11-29T06:43:06.451Z | yes | 505 | 721 | 5446 | 0 | 0 | 10 | – |
| docx-5 export 2 min 660 s | 2026-11-29T04:33:58.823Z | yes | 502 | 719 | 5438 | 0 | 0 | 5 | – |
| docx-5 export 2 min 660 s | 2026-11-29T05:44:36.119Z | no | 526 | 747 | 5441 | 0 | 0 | 5 | – |
| docx-5 export 2 min 660 s | 2026-11-29T06:55:24.004Z | yes | 531 | 752 | 5441 | 0 | 0 | 5 | – |
| docx-5 export 5 min 660 s | 2026-11-29T04:46:09.299Z | yes | 535 | 724 | 5435 | 0 | 0 | 2 | – |
| docx-5 export 5 min 660 s | 2026-11-29T05:56:50.201Z | yes | 509 | 729 | 5436 | 0 | 0 | 2 | – |
| docx-5 export 5 min 660 s | 2026-11-29T07:07:40.778Z | yes | 531 | 721 | 5434 | 0 | 0 | 2 | – |
| pptx-5 | 2026-11-29T04:17:33.818Z | yes | 496 | 716 | 1831 | 0 | 0 | 0 | – |
| pptx-5 | 2026-11-29T05:28:08.653Z | yes | 493 | 715 | 1831 | 0 | 0 | 0 | – |
| pptx-5 | 2026-11-29T06:38:54.836Z | yes | 495 | 716 | 1831 | 0 | 0 | 0 | – |
| xlsx-5 | 2026-11-29T04:13:22.615Z | yes | 491 | 710 | 1829 | 0 | 0 | 0 | – |
| xlsx-5 | 2026-11-29T05:23:58.020Z | yes | 494 | 714 | 1830 | 0 | 0 | 0 | – |
| xlsx-5 | 2026-11-29T06:34:41.996Z | yes | 495 | 673 | 1829 | 0 | 0 | 0 | – |

## Method

### Stack

`TestVaultCryptPadMeasure` (`internal/api/vault_measure_test.go`) stands up the same stack as
`TestVaultBrowserPersonalVault` with `KYDRIVE_VAULT_BROWSER_GATEWAY=1` and the CryptPad fixture:

- KyDrive (SQLite) and the vault witness, in the Go test process, over loopback HTTP;
- the staging gateway and the pinned CryptPad 2026.10.1 relay from
  `deploy/vault-gateway/compose.yml`, unchanged: gateway `mem_limit` 512 MiB, relay 2 GiB;
- the staging vault site (`scripts/build-vault-browser.sh`) and the signed CryptPad asset origin
  from the 27 Nov proof bundle (`deploy/vault-browser/cryptpad-proof.mjs`);
- `scripts/measure-cryptpad.mjs`, which drives Chrome and samples everything.

Each run is a fresh Compose project, so each container's `memory.peak` covers one run. No product
code changed. The harness only counts requests and, in two marked places, rewrites the source
address KyDrive sees (below).

### Editors

- **Office editors** are real: a linked vault browser in its own Chrome, with the patched
  CryptPad Office editor from the staging fixture, opened with **Edit together**. Each run has at
  most 3, because each needs about 1 GiB and the run shares a 6 GiB memory scope.
- **Protocol editors** fill the rest of each profile. Each is a socket opened by a linked vault
  page, as CryptPad's own client does. It holds its own one-minute edit lease, renews it every
  25 seconds against a fresh witness checkpoint, joins every room of the binding, answers relay
  PINGs and sends room messages at the rate and size the Office editors produced in the same run.
  In a room with Office editors it replays recent signed frames from that room, because the relay
  verifies every message against the room's validate key and refuses unsigned ones
  (`FAILED_VALIDATION`). So the relay verifies, stores and fans out each one as it would a real
  edit. Office editors receive those frames as well. Rooms with only protocol editors have no
  validate key, so they get random ciphertext of the same size. Up to 6 protocol editors share
  one linked page.
- Every editor is a member of one shared vault. Each document is a synthetic fixture from the
  27 Nov bundle (`edit.docx`, `budget.xlsx`, `deck.pptx`), saved as encrypted revision 1.

### Load

- **Typing rate:** 3 characters per second per editor, continuously, on every editor at once
  (about 36 words per minute). That is a worst case: real editors pause. DOCX types keys into the
  editor. XLSX sets a cell and PPTX appends text to a shape through the Office SDK, once a
  second, as the staging proof does. CryptPad Office sent one room message per DOCX keystroke.
- **Warm-up:** 30 seconds of Office typing calibrates the protocol editors. Then the
  measurement window runs for 180 seconds (load profiles) or 660 seconds (export runs).
- **Automatic export:** the editor's own timer is not built yet (willowbank owns the editor), so
  the harness clicks **Save encrypted Office revision** every N minutes on the first Office editor
  of each document. That converts in the browser, encrypts with age and uploads a signed revision.
  The no-export baseline is the 180-second `docx-5` run. The harness refuses export runs for
  profiles that have a document without an Office editor, which would understate the cost.

### Metrics

Sampled once a second through the window:

- **Containers:** working set (cgroup `memory.current` less `inactive_file`), as `docker stats`
  shows it. The cgroup comes from each container's init process; a missing counter fails the run. Peak and p95 are over the window. The cgroup `memory.peak` (container lifetime,
  page cache included) and OOM kills are read at the end. CPU seconds come from `cpu.stat`.
- **KyDrive:** RSS of the Go test process, which also holds the witness and the static file
  servers, so it overstates a KyDrive server. Also its CPU seconds, and counts of all requests,
  relay checks, 429s, editor sessions, revision and checkpoint uploads and their bytes.
- **Relay-check rate:** the mean per minute, and the largest count in any 60-second window,
  against the 6,000 per source IP per minute limit in `vault_documents.go`.
- **Bytes stored per hour:** KyDrive revision and checkpoint upload bytes, and the growth of the
  relay's `/cryptpad/datastore` (room history) and `/cryptpad/blob`.
- **Browsers:** PSS and CPU of each Office editor's Chrome process tree, and of the shared Chrome
  that hosts the protocol editors.
- **Stack peak:** the largest per-sample sum of relay, gateway and KyDrive.

### Source addresses

All browsers run on one host, so KyDrive sees one source address, as for an office behind one NAT.

- **Setup:** linking 6 accounts and adding them to one vault exceeds KyDrive's limit of 240
  signed vault requests per minute per source IP. Until the measurement window starts, the
  harness gives each browser request one of 64 documentation-range addresses. Setup is not
  measured.
- **Window, `product`:** every request keeps its real address, and all of the gateway's relay
  checks come from the gateway's one address, as deployed.
- **Window, `spread`:** for the runs marked `limit spread`, the gateway's relay checks rotate over
  64 documentation-range addresses (`KYDRIVE_CRYPTPAD_RELAY_LIMIT=spread`). This measures the
  stack's cost beyond the limit. It changes nothing in the product.

### Comparison baseline

Euro-Office's peak was not measured. The 27 Nov bake-off
(`~/Downloads/office-bakeoff-2026-11-27/` on Major, `idle-before.json`) measured Euro-Office's
container at 2,219 MiB idle (working set, with its PostgreSQL, RabbitMQ and Redis), CryptPad at
510 MiB and KyDrive at 20 MiB. The pass mark is CryptPad's relay plus gateway at peak load at
least 1 GiB below Euro-Office idle: at most 1,195 MiB. KyDrive runs with either editor, so it is
not counted on either side. Euro-Office under load would only use more, so the comparison is
conservative.

## Environment

- Major: Intel Core i9-10900KF (10 cores, 20 threads), 31 GiB RAM, Fedora 45, kernel
  7.2.15-300.fc45.x86_64, cgroup v2 with the systemd driver.
- Docker Engine 29.9.3, Compose 5.7.0. CryptPad 2026.10.1
  (`cryptpad/cryptpad@sha256:b1129d954692e9b8a7d198e79d3080d3627051c95137bbf41a7d2683aa53305d`).
- Chrome 157.0.8103.38 headless, Playwright Core 1.65.1, Node 22.23.1, Go 1.27.4.
- Each run took one of Major's shared heavy-job slots (`kslot`: 6 GiB, no swap), holding the
  Go test, Node and every Chrome. Containers ran under Docker with their Compose limits. Other
  workers' test suites ran on the host at the same time, so CPU seconds are a little high and
  latencies are not comparable to the 27 Nov bake-off.
- KyDrive `origin/master` at `5ca5e0e`.

## Reproduce

Prepare a fresh copy of the 27 Nov CryptPad proof bundle with its `prepare.sh` (see
`docs/VAULT-INTEGRATION.md`, "DOCX integration fixture"), then remove its preparation relay.
Build the web UI and install its dependencies. Then:

```sh
scripts/measure-cryptpad.sh --dry-run /abs/proof /abs/results   # no Docker or Chrome needed
scripts/measure-cryptpad.sh /abs/proof /abs/results 3           # the full matrix, about 5 hours
scripts/measure-cryptpad.sh /abs/proof /abs/results 3 docx-20+spread docx-5@2:660
```

A run spec is `PROFILE[@EXPORT_MINUTES[:SECONDS]][+spread]`. Each run writes one JSON result and
its log, and the script ends with the tables in this document. The asset origin binds the fixed
port 18951, so run one matrix at a time per host.

## CX23 (4 GiB) profile

This follow-up to F7 tests the **2 vCPU / 4 GiB budget**, not an actual Hetzner VM. The
measurement uses the #232 harness at `7289330` (before #224 history metering), with the same
pinned CryptPad 2026.10.1 relay, synthetic Office files, and a fresh SQLite vault in every run.
This keeps the peak-load rerun comparable to the original. Two points were also repeated
on `8fec93a` (after #224). Neither set qualifies a hosted cell or a PostgreSQL install.

### Method and limits

- Same host and browser toolchain as the original matrix; nested Docker Engine 29.10.1.
- One cgroup v2 held the KyDrive test process (including the witness), staging gateway,
  CryptPad relay, and a private nested Docker daemon. Before each run the runner asserted
  `memory.max = 4294967296`, `memory.swap.max = 0`, and `cpu.max = 200000 100000` (two CPUs'
  time per period, not CPU affinity). Both service cgroups and the Go process were descendants.
  A separate cap control filled a private tmpfs: the process was killed, the parent cgroup
  peaked at exactly 4 GiB, and peak swap stayed zero. This is the kernel limit corresponding to
  `MemoryMax=4G`, not a sum of per-service limits.
- The original gateway and relay limits of 512 MiB and 2 GiB still applied within the stack.
  The browser driver and Chrome ran outside the stack cap, in a separate 6 GiB host budget.
  The harness uploaded only encrypted revisions. Host OS, outer Docker, and other deployments
  on the host are not counted; the nested daemon and test server overhead are counted.
- As in the earlier matrix, each measured window is 180 seconds after warm-up. At most three
  editors per run were real Office browsers; the rest were linked protocol editors. DOCX
  editors offered three changes per second; XLSX and PPTX offered one. No exports were scheduled
  in this peak-load rerun. Setup time is not counted in rates or working-set peaks.
- **Product** uses the standard limits during the measured window. **Spread** distributes
  only the test gateway's relay checks across synthetic source addresses, as above. **Lifted**
  also raises the local staging gateway admission caps and spreads browser requests, to see
  resource cost beyond admission. The tested gateway normally admits at most 32 concurrent sockets;
  lifted results cannot be read as supported capacity. No product or schema change is proposed.
- The stack working-set peak is the largest one-second sample of the parent cgroup's
  `memory.current` less `inactive_file`. Cgroup peaks are `memory.peak` (include cache and
  setup, from the last sample). CPU includes the whole parent cgroup; two saturated CPUs spend
  about 120 CPU-s/min. OOM kills counted at the parent include descendant kills; a parent
  count does not by itself identify which limit was reached. Clean means the harness finished
  with no socket closes, renewal/protocol errors, or short Office typing loops. Compare relay
  checks to expected fanout as a second check on whether the offered load was served.

### What fits

**80 open documents and 80 concurrent editors, one per document, is the largest clean tested
point with staged admission limits lifted.** All three windows finished. The stack's cgroup
peak was **2,226 MiB (2,190–2,227)**, including cache and setup; the relay's own peak was already
near its 2 GiB limit. This is a lower bound for this fixture, not evidence that the unmodified
gateway can admit 80 editors. Forty single-editor documents also completed all three windows.

Concentrating editors in **one** document is more expensive than opening more documents:

- **20 concurrent editors** sustained the offered typing load with relay checks spread, below
  both budgets: **771 MiB (767–796)** cgroup peak and **71.8 CPU-s/min (62.8–77.9)**.
  This was the largest clean one-document point tested. It fails with product limits on.
- **30 editors** with checks spread saturated two CPUs and fell behind despite fitting in
  memory: the gateway processed **82% (77–95%)** of the expected relay checks and the Office
  typing loops could not keep up.
- **40 editors** with staged caps lifted saturated two CPUs and ran the relay into its own
  **2 GiB** cgroup limit in all three runs. The relay disappeared 148–171 seconds into the
  window; its final container status reported OOM. The enclosing stack peaked at
  **2,276 MiB (2,236–2,443)** at the last sample. Raising the host RAM budget alone would not
  fix either failure.

With **product limits** the single-editor DOCX and five-editor DOCX/XLSX/PPTX controls fit.
At 20 editors (one DOCX or ten DOCX documents with two editors each), the relay-check limiter
refused checks and sockets closed. Those lower memory figures are not sustainable-load figures.
Five is the largest clean editor count tested without spreading requests; the exact passing
product-limit document count is **unproven**. The tests did not locate an absolute maximum
between adjacent passing and failing points.

**Unproven:** sustained load above 80 open documents (the 100-document attempts lost a load
browser during setup; the 160-document attempt hit the fixture login limit). The higher
single-document 80-editor attempt also lost a load browser before sampling. These are not
server OOMs or capacity measurements. A real CX23, OS and PostgreSQL headroom, many real Office
browsers, large documents, automatic exports under the cap, and multi-hour sessions remain
unproven. These numbers do not clear the hosted launch gate.

### Capped comparison results (pre-#224)

Three measured runs per point, with median and min–max range. A clean run must sustain
load, not just stay under the memory limit. Expected relay checks are the typing fanout from
[Other findings](#other-findings); control traffic explains values just above 100%.
None of the measured runs exhausted the **parent** 4 GiB limit.

| Documents × editors per document | Limits | Clean / sampled | Whole-stack working set, MiB | Whole-stack cgroup peak, MiB | Relay cgroup peak, MiB | Stack CPU-s/min | Relay checks (% of expected) |
|---|---|---:|---:|---:|---:|---:|---:|
| DOCX 1×1 | product | 3/3 | 689 (687–694) | 717 (716–718) | 476 (473–476) | 1.1 (1.1–1.4) | 102 (102–102) |
| DOCX 1×5 | product | 3/3 | 767 (722–921) | 791 (735–1153) | 483 (473–594) | 7.9 (7.8–8.4) | 101 (101–101) |
| PPTX 1×5 | product | 3/3 | 707 (706–763) | 748 (719–771) | 474 (474–486) | 2.8 (2.8–3.0) | 102 (102–102) |
| XLSX 1×5 | product | 3/3 | 758 (753–764) | 761 (759–768) | 475 (473–477) | 2.9 (2.8–3.2) | 102 (102–102) |
| DOCX 1×20 | product | 0/3 | 601 (597–601) | 766 (766–780) | 477 (475–477) | 1.2 (1.2–1.6) | 1 (1–1) |
| DOCX 1×20 | spread | 3/3 | 657 (621–660) | 771 (767–796) | 535 (535–550) | 71.8 (62.8–77.9) | 100 (100–100) |
| DOCX 1×30 | spread | 0/3 | 804 (688–986) | 847 (786–1107) | 688 (564–857) | 119.9 (119.8–119.9) | 82 (77–95) |
| DOCX 1×40 | lifted | 0/3 | 2222 (2214–2232) | 2276 (2236–2443) | 2048 (2048–2048) | 119.9 (119.9–120.0) | 45 (43–53) |
| DOCX 10×2 | product | 0/3 | 847 (829–849) | 885 (861–896) | 724 (714–739) | 6.3 (6.1–7.3) | 29 (29–30) |
| DOCX 10×2 | spread | 3/3 | 895 (875–904) | 921 (910–966) | 796 (782–796) | 20.0 (19.1–21.9) | 101 (101–101) |
| DOCX 20×1 | spread | 3/3 | 886 (883–913) | 932 (909–1034) | 803 (781–824) | 18.4 (16.0–19.8) | 101 (101–101) |
| DOCX 40×1 | lifted | 3/3 | 1472 (1416–1526) | 1529 (1498–1676) | 1387 (1311–1395) | 28.9 (26.4–29.8) | 101 (101–101) |
| DOCX 80×1 | lifted | 3/3 | 2059 (2053–2069) | 2226 (2190–2227) | 1994 (1992–2004) | 53.3 (49.4–55.4) | 101 (101–101) |

#### Individual capped runs

WS is the peak parent working set. Start is the run start, before warm-up. Refusals and socket
closes include setup. OOM kills use
parent cgroup counters at exit where available (including the relay's nested limit), so an
OOM between the last sample and exit still counts. For the three relay OOMs, rates and peaks
are over the available samples, not an extrapolation of the full window.

| Profile | Limits | Repeat | Start (UTC) | Seconds sampled | Stack WS / cgroup peak, MiB | Relay cgroup peak, MiB | CPU-s/min | Checks/min | Refused checks | Closed sockets | OOM kills | Outcome |
|---|---|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---|
| DOCX 1×1 | product | 1 | 2026-11-29 16:14:21 | 180 | 687 / 716 | 473 | 1.1 | 368 | 0 | 0 | 0 | clean |
| DOCX 1×1 | product | 2 | 2026-11-29 17:10:54 | 180 | 694 / 717 | 476 | 1.1 | 368 | 0 | 0 | 0 | clean |
| DOCX 1×1 | product | 3 | 2026-11-29 18:16:48 | 180 | 689 / 718 | 476 | 1.4 | 368 | 0 | 0 | 0 | clean |
| DOCX 1×5 | product | 1 | 2026-11-29 13:50:25 | 180 | 921 / 1153 | 594 | 7.8 | 5438 | 0 | 0 | 0 | clean |
| DOCX 1×5 | product | 2 | 2026-11-29 17:06:17 | 180 | 767 / 791 | 483 | 7.9 | 5438 | 0 | 0 | 0 | clean |
| DOCX 1×5 | product | 3 | 2026-11-29 18:12:14 | 180 | 722 / 735 | 473 | 8.4 | 5432 | 0 | 0 | 0 | clean |
| PPTX 1×5 | product | 1 | 2026-11-29 16:23:16 | 180 | 763 / 771 | 474 | 2.8 | 1833 | 0 | 0 | 0 | clean |
| PPTX 1×5 | product | 2 | 2026-11-29 17:20:04 | 180 | 707 / 748 | 486 | 2.8 | 1831 | 0 | 0 | 0 | clean |
| PPTX 1×5 | product | 3 | 2026-11-29 18:25:48 | 180 | 706 / 719 | 474 | 3.0 | 1831 | 0 | 0 | 0 | clean |
| XLSX 1×5 | product | 1 | 2026-11-29 16:18:42 | 180 | 764 / 768 | 477 | 2.9 | 1829 | 0 | 0 | 0 | clean |
| XLSX 1×5 | product | 2 | 2026-11-29 17:15:24 | 180 | 753 / 759 | 473 | 2.8 | 1829 | 0 | 0 | 0 | clean |
| XLSX 1×5 | product | 3 | 2026-11-29 18:21:12 | 180 | 758 / 761 | 475 | 3.2 | 1829 | 0 | 0 | 0 | clean |
| DOCX 1×20 | product | 1 | 2026-11-29 16:27:48 | 180 | 597 / 780 | 477 | 1.2 | 801 | 26 | 26 | 0 | relay-check refusals |
| DOCX 1×20 | product | 2 | 2026-11-29 17:24:37 | 180 | 601 / 766 | 477 | 1.2 | 824 | 27 | 26 | 0 | relay-check refusals |
| DOCX 1×20 | product | 3 | 2026-11-29 18:30:22 | 180 | 601 / 766 | 475 | 1.6 | 860 | 26 | 26 | 0 | relay-check refusals |
| DOCX 1×20 | spread | 1 | 2026-11-29 13:57:10 | 180 | 621 / 796 | 535 | 71.8 | 75724 | 0 | 0 | 0 | clean |
| DOCX 1×20 | spread | 2 | 2026-11-29 17:01:37 | 180 | 657 / 767 | 550 | 77.9 | 75562 | 0 | 0 | 0 | clean |
| DOCX 1×20 | spread | 3 | 2026-11-29 18:07:36 | 180 | 660 / 771 | 535 | 62.8 | 75354 | 0 | 0 | 0 | clean |
| DOCX 1×30 | spread | 1 | 2026-11-29 14:14:26 | 180 | 986 / 1107 | 857 | 119.9 | 129468 | 0 | 0 | 0 | degraded |
| DOCX 1×30 | spread | 2 | 2026-11-29 16:47:27 | 180 | 804 / 847 | 688 | 119.8 | 137824 | 0 | 0 | 0 | degraded |
| DOCX 1×30 | spread | 3 | 2026-11-29 17:49:20 | 180 | 688 / 786 | 564 | 119.9 | 158715 | 0 | 0 | 0 | degraded |
| DOCX 1×40 | lifted | 1 | 2026-11-29 15:54:16 | 148 | 2222 / 2443 | 2048 | 119.9 | 131625 | 0 | 20 | 1 | relay OOM |
| DOCX 1×40 | lifted | 2 | 2026-11-29 16:42:41 | 147 | 2214 / 2276 | 2048 | 120.0 | 127515 | 0 | 11 | 3 | relay OOM |
| DOCX 1×40 | lifted | 3 | 2026-11-29 17:44:15 | 170 | 2232 / 2236 | 2048 | 119.9 | 156444 | 0 | 5 | 3 | relay OOM |
| DOCX 10×2 | product | 1 | 2026-11-29 16:32:25 | 180 | 829 / 885 | 724 | 6.3 | 3104 | 29 | 29 | 0 | relay-check refusals |
| DOCX 10×2 | product | 2 | 2026-11-29 17:29:14 | 180 | 847 / 896 | 739 | 6.1 | 3236 | 29 | 29 | 0 | relay-check refusals |
| DOCX 10×2 | product | 3 | 2026-11-29 18:35:13 | 180 | 849 / 861 | 714 | 7.3 | 3175 | 31 | 29 | 0 | relay-check refusals |
| DOCX 10×2 | spread | 1 | 2026-11-29 14:01:50 | 180 | 875 / 966 | 796 | 19.1 | 10877 | 0 | 0 | 0 | clean |
| DOCX 10×2 | spread | 2 | 2026-11-29 16:56:58 | 180 | 904 / 921 | 796 | 20.0 | 10873 | 0 | 0 | 0 | clean |
| DOCX 10×2 | spread | 3 | 2026-11-29 18:02:58 | 180 | 895 / 910 | 782 | 21.9 | 10873 | 0 | 0 | 0 | clean |
| DOCX 20×1 | spread | 1 | 2026-11-29 14:09:36 | 180 | 883 / 1034 | 824 | 16.0 | 7273 | 0 | 0 | 0 | clean |
| DOCX 20×1 | spread | 2 | 2026-11-29 16:52:17 | 180 | 913 / 932 | 803 | 18.4 | 7272 | 0 | 0 | 0 | clean |
| DOCX 20×1 | spread | 3 | 2026-11-29 17:54:09 | 180 | 886 / 909 | 781 | 19.8 | 7272 | 0 | 0 | 0 | clean |
| DOCX 40×1 | lifted | 1 | 2026-11-29 15:15:31 | 180 | 1526 / 1676 | 1395 | 29.8 | 14526 | 0 | 0 | 0 | clean |
| DOCX 40×1 | lifted | 2 | 2026-11-29 16:02:52 | 180 | 1472 / 1529 | 1387 | 28.9 | 14527 | 0 | 0 | 0 | clean |
| DOCX 40×1 | lifted | 3 | 2026-11-29 17:39:18 | 180 | 1416 / 1498 | 1311 | 26.4 | 14524 | 0 | 0 | 0 | clean |
| DOCX 80×1 | lifted | 1 | 2026-11-29 15:21:21 | 180 | 2059 / 2226 | 2004 | 53.3 | 29033 | 0 | 0 | 0 | clean |
| DOCX 80×1 | lifted | 2 | 2026-11-29 16:37:07 | 180 | 2053 / 2190 | 1992 | 55.4 | 29032 | 0 | 0 | 0 | clean |
| DOCX 80×1 | lifted | 3 | 2026-11-29 17:33:52 | 180 | 2069 / 2227 | 1994 | 49.4 | 29034 | 0 | 0 | 0 | clean |

### History-metered spot checks (post-#224)

The same harness and caps on `8fec93a` used the staging gateway's test signing key so KyDrive
could reserve and account for relay history. Five editors with product limits and twenty
editors with relay checks spread each finished three of three runs. Both peaked below 800 MiB
for the full cgroup. These are separate measurements, not evidence that the 30-, 40-, or
80-editor results carry over to #224. Those profiles on the metered build are **unproven**.

| Documents × editors per document | Limits | Clean / sampled | Whole-stack working set, MiB | Whole-stack cgroup peak, MiB | Relay cgroup peak, MiB | Stack CPU-s/min | Relay checks (% of expected) |
|---|---|---:|---:|---:|---:|---:|---:|
| DOCX 1×5 | product | 3/3 | 769 (768–773) | 775 (773–777) | 474 (474–475) | 9.8 (9.7–9.9) | 101 (101–101) |
| DOCX 1×20 | spread | 3/3 | 659 (659–662) | 773 (768–781) | 530 (530–531) | 65.7 (64.3–65.7) | 100 (100–100) |

| Profile | Limits | Repeat | Start (UTC) | Seconds sampled | Stack WS / cgroup peak, MiB | Relay cgroup peak, MiB | CPU-s/min | Checks/min | Refused checks | Closed sockets | OOM kills | Outcome |
|---|---|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---|
| DOCX 1×5 | product | 1 | 2026-11-29 18:39:58 | 180 | 773 / 777 | 474 | 9.8 | 5432 | 0 | 0 | 0 | clean |
| DOCX 1×5 | product | 2 | 2026-11-29 18:49:06 | 180 | 768 / 775 | 474 | 9.7 | 5432 | 0 | 0 | 0 | clean |
| DOCX 1×5 | product | 3 | 2026-11-29 18:58:15 | 180 | 769 / 773 | 475 | 9.9 | 5432 | 0 | 0 | 0 | clean |
| DOCX 1×20 | spread | 1 | 2026-11-29 18:44:32 | 180 | 659 / 768 | 530 | 64.3 | 74591 | 0 | 0 | 0 | clean |
| DOCX 1×20 | spread | 2 | 2026-11-29 18:53:41 | 180 | 659 / 773 | 531 | 65.7 | 75367 | 0 | 0 | 0 | clean |
| DOCX 1×20 | spread | 3 | 2026-11-29 19:02:48 | 180 | 662 / 781 | 530 | 65.7 | 75731 | 0 | 0 | 0 | clean |
