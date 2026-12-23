# UI-307 rendered verification manifest

PR #307 · independent read-only verification (UI-17 / UIC-11, CONTRIBUTING "screenshots for UI changes").

## Tested revisions

| Role | Ref | SHA |
|---|---|---|
| base | origin/main | `c475fcb` |
| head | current branch HEAD (includes the latest RAM fixes) | `24d9172` |

Both revisions were extracted with `git archive` into `/tmp/opencode/ui-307/{base,head}`; the working tree was clean.

## Environment

- OS: AlmaLinux 10.3 (Mauve Lion), Linux, headless.
- Browser: Chromium 148.0.7778.96 driven by Playwright 1.60.0 (Node v22.23.0).
- Viewports: 1920×1080 and 480×900, deviceScaleFactor 1.
- Serving: each revision's `internal/assets/static` over a plain static HTTP server.
- Mock scope: every `/api/*` response stubbed with one shared payload set (identical for base and head) via Playwright route interception; the `/api/ws` WebSocket is mocked. No live HFDesk server, Hub access or real cache was used.
- Representative data: one long-id GGUF search result (`org/very-long-model-name-Q4_K_M`), 3 repository files, 5 community threads, 2 jobs (running + queued), 3 cache repositories, 2 history entries, 2 mirror targets, settings with 64 GiB RAM budget and 25 Mbit/s speed cap.

## Files

All images are in `/tmp/opencode/ui-307/shots/`.

| File | Viewport | Revision | What it shows |
|---|---|---|---|
| `settings-ram-row-1920-base.png` | 1920 | base | Settings → "Recommended quant RAM budget" row. base: plain number input (64). head: presets 32/64/128/256 (64 pressed) + ±16 stepper + GiB unit. |
| `settings-max-speed-row-1920-base.png` | 1920 | base | Settings → "Max speed" row. Both show presets 5/15/25/50/Unlim (25 pressed) + stepper + Mbit/s; head uses the shared preset classes (visual result unchanged). |
| `settings-header-1920-base.png` | 1920 | base | Settings page header (title, subtitle, config/targets chips, Save Settings / Reset defaults). base and head look the same. |
| `models-detail-header-1920-base.png` | 1920 | base | Models detail header for org/very-long-model-name-Q4_K_M with Analyzer 1/2 switch, HF Hub and Refresh. base: actions at the far right. head: actions grouped beside the repository id; id capped at 48ch with full-id title. |
| `community-toolbar-1920-base.png` | 1920 | base | Community toolbar ("5 threads" summary + Type filter). base: summary and filter spread apart. head: grouped at the start edge. |
| `files-footer-1920-base.png` | 1920 | base | Files tab footer with "2 selected · 3.7 GB" summary and Download selected / Clear. base: Clear before Download, actions pushed right. head: Download selected then Clear, grouped beside the summary. |
| `active-job-card-1920-base.png` | 1920 | base | Active Jobs card for a running job (42%, Pause/Cancel). base: status/actions at the far right. head: status/actions beside the repository name. |
| `cache-header-1920-base.png` | 1920 | base | Local Cache page header (Rebuild / Refresh). base: actions at the far right; at 480 Refresh is clipped. head: actions beside the title; both fit at 480. |
| `cache-toolbar-1920-base.png` | 1920 | base | Local Cache toolbar (search, All/Models/Datasets filter, sort, view toggle). base: view toggle at the far right. head: view toggle grouped with sort. |
| `mirror-header-1920-base.png` | 1920 | base | Mirror page header (Refresh / Add Target). base: actions at the far right; at 480 Add Target is clipped. head: actions beside the title; both fit at 480. |
| `history-header-1920-base.png` | 1920 | base | History page header (Refresh). base: button at the far right. head: button beside the title; at 480 it stays inside the header. |
| `settings-ram-row-480-base.png` | 480 | base | Settings → "Recommended quant RAM budget" row. base: plain number input (64). head: presets 32/64/128/256 (64 pressed) + ±16 stepper + GiB unit. |
| `settings-max-speed-row-480-base.png` | 480 | base | Settings → "Max speed" row. Both show presets 5/15/25/50/Unlim (25 pressed) + stepper + Mbit/s; head uses the shared preset classes (visual result unchanged). |
| `settings-header-480-base.png` | 480 | base | Settings page header (title, subtitle, config/targets chips, Save Settings / Reset defaults). base and head look the same. |
| `models-page-480-base.png` | 480 | base | models-page |
| `models-detail-header-480-base.png` | 480 | base | Models detail header for org/very-long-model-name-Q4_K_M with Analyzer 1/2 switch, HF Hub and Refresh. base: actions at the far right. head: actions grouped beside the repository id; id capped at 48ch with full-id title. |
| `community-toolbar-480-base.png` | 480 | base | Community toolbar ("5 threads" summary + Type filter). base: summary and filter spread apart. head: grouped at the start edge. |
| `files-footer-480-base.png` | 480 | base | Files tab footer with "2 selected · 3.7 GB" summary and Download selected / Clear. base: Clear before Download, actions pushed right. head: Download selected then Clear, grouped beside the summary. |
| `active-job-card-480-base.png` | 480 | base | Active Jobs card for a running job (42%, Pause/Cancel). base: status/actions at the far right. head: status/actions beside the repository name. |
| `cache-header-480-base.png` | 480 | base | Local Cache page header (Rebuild / Refresh). base: actions at the far right; at 480 Refresh is clipped. head: actions beside the title; both fit at 480. |
| `cache-toolbar-480-base.png` | 480 | base | Local Cache toolbar (search, All/Models/Datasets filter, sort, view toggle). base: view toggle at the far right. head: view toggle grouped with sort. |
| `mirror-header-480-base.png` | 480 | base | Mirror page header (Refresh / Add Target). base: actions at the far right; at 480 Add Target is clipped. head: actions beside the title; both fit at 480. |
| `history-header-480-base.png` | 480 | base | History page header (Refresh). base: button at the far right. head: button beside the title; at 480 it stays inside the header. |
| `settings-ram-row-1920-head.png` | 1920 | head | Settings → "Recommended quant RAM budget" row. base: plain number input (64). head: presets 32/64/128/256 (64 pressed) + ±16 stepper + GiB unit. |
| `settings-max-speed-row-1920-head.png` | 1920 | head | Settings → "Max speed" row. Both show presets 5/15/25/50/Unlim (25 pressed) + stepper + Mbit/s; head uses the shared preset classes (visual result unchanged). |
| `settings-header-1920-head.png` | 1920 | head | Settings page header (title, subtitle, config/targets chips, Save Settings / Reset defaults). base and head look the same. |
| `models-detail-header-1920-head.png` | 1920 | head | Models detail header for org/very-long-model-name-Q4_K_M with Analyzer 1/2 switch, HF Hub and Refresh. base: actions at the far right. head: actions grouped beside the repository id; id capped at 48ch with full-id title. |
| `community-toolbar-1920-head.png` | 1920 | head | Community toolbar ("5 threads" summary + Type filter). base: summary and filter spread apart. head: grouped at the start edge. |
| `files-footer-1920-head.png` | 1920 | head | Files tab footer with "2 selected · 3.7 GB" summary and Download selected / Clear. base: Clear before Download, actions pushed right. head: Download selected then Clear, grouped beside the summary. |
| `active-job-card-1920-head.png` | 1920 | head | Active Jobs card for a running job (42%, Pause/Cancel). base: status/actions at the far right. head: status/actions beside the repository name. |
| `cache-header-1920-head.png` | 1920 | head | Local Cache page header (Rebuild / Refresh). base: actions at the far right; at 480 Refresh is clipped. head: actions beside the title; both fit at 480. |
| `cache-toolbar-1920-head.png` | 1920 | head | Local Cache toolbar (search, All/Models/Datasets filter, sort, view toggle). base: view toggle at the far right. head: view toggle grouped with sort. |
| `mirror-header-1920-head.png` | 1920 | head | Mirror page header (Refresh / Add Target). base: actions at the far right; at 480 Add Target is clipped. head: actions beside the title; both fit at 480. |
| `history-header-1920-head.png` | 1920 | head | History page header (Refresh). base: button at the far right. head: button beside the title; at 480 it stays inside the header. |
| `settings-ram-row-480-head.png` | 480 | head | Settings → "Recommended quant RAM budget" row. base: plain number input (64). head: presets 32/64/128/256 (64 pressed) + ±16 stepper + GiB unit. |
| `settings-max-speed-row-480-head.png` | 480 | head | Settings → "Max speed" row. Both show presets 5/15/25/50/Unlim (25 pressed) + stepper + Mbit/s; head uses the shared preset classes (visual result unchanged). |
| `settings-header-480-head.png` | 480 | head | Settings page header (title, subtitle, config/targets chips, Save Settings / Reset defaults). base and head look the same. |
| `models-page-480-head.png` | 480 | head | models-page |
| `models-detail-header-480-head.png` | 480 | head | Models detail header for org/very-long-model-name-Q4_K_M with Analyzer 1/2 switch, HF Hub and Refresh. base: actions at the far right. head: actions grouped beside the repository id; id capped at 48ch with full-id title. |
| `community-toolbar-480-head.png` | 480 | head | Community toolbar ("5 threads" summary + Type filter). base: summary and filter spread apart. head: grouped at the start edge. |
| `files-footer-480-head.png` | 480 | head | Files tab footer with "2 selected · 3.7 GB" summary and Download selected / Clear. base: Clear before Download, actions pushed right. head: Download selected then Clear, grouped beside the summary. |
| `active-job-card-480-head.png` | 480 | head | Active Jobs card for a running job (42%, Pause/Cancel). base: status/actions at the far right. head: status/actions beside the repository name. |
| `cache-header-480-head.png` | 480 | head | Local Cache page header (Rebuild / Refresh). base: actions at the far right; at 480 Refresh is clipped. head: actions beside the title; both fit at 480. |
| `cache-toolbar-480-head.png` | 480 | head | Local Cache toolbar (search, All/Models/Datasets filter, sort, view toggle). base: view toggle at the far right. head: view toggle grouped with sort. |
| `mirror-header-480-head.png` | 480 | head | Mirror page header (Refresh / Add Target). base: actions at the far right; at 480 Add Target is clipped. head: actions beside the title; both fit at 480. |
| `history-header-480-head.png` | 480 | head | History page header (Refresh). base: button at the far right. head: button beside the title; at 480 it stays inside the header. |
| `ram-stepper-loaded64-1920-head.png` | 1920 | head | Interaction evidence: settings loaded with 64 GiB. Value 64, preset 64 pressed, decrease and increase both enabled. |
| `ram-stepper-reset-1920-head.png` | 1920 | head | Interaction evidence: after "Reset defaults" (confirm accepted). Value empty, no preset pressed, decrease visibly disabled. |
| `ram-focus-ring-1920-head.png` | 1920 | head | Interaction evidence: keyboard Tab from #verify lands on RAM preset 32 with a visible focus ring (:focus-visible). Further Tabs reach preset 64/128/256, stepper decrease, the input and stepper increase. |
| `ram-stepper-load-empty-1920-head.png` | 1920 | head | Interaction evidence: settings loaded with availableRamBytes = 0. Value empty, no preset pressed, decrease disabled. |

## Surfaces that could not be rendered

- **Models detail, Community and Files at 480 px in the unmodified layout.** The shipped split layout gives the detail panel 0 px width (sidebar 200 + list panel min-width 300 > 480; detail panel at x=507, width 0) in both revisions, so the header/toolbar/footer cannot be reached or seen. The `models-page-480-*.png` shots document the real state; the `*-480-*` detail shots are an explicitly adapted capture with `.sidebar { display: none }` injected by the harness (detail content width 173 px), so the changed header can still be exercised at a narrow width. This is a pre-existing layout limitation, not a PR #307 change.
- **Native number-field spin buttons.** UIC-04 requires judging UA affordances from the rendered control. `style.css` suppresses `::-webkit-inner-spin-button/outer-spin-button` for `.stepper-control` inputs, and no spin buttons appear in the rendered RAM/speed stepper screenshots; a computed-style probe of the pseudo-element returned `auto` and is inconclusive, so this rests on the source rule plus the rendered images.

## Interaction evidence (head only)

- RAM budget, after settings load with 64 GiB: `value=64`, preset 64 `aria-pressed=true`, decrease and increase enabled.
- RAM budget, after "Reset defaults": `value=""`, no preset pressed, decrease disabled, increase enabled.
- RAM budget, after settings load with `availableRamBytes=0`: `value=""`, decrease disabled.
- RAM budget, value typed as 0: decrease disabled.
- Keyboard: Tab from `#verify` focuses RAM preset 32 with `:focus-visible`; continuing reaches presets 64/128/256, stepper decrease, the number input and stepper increase (all `:focus-visible`).
- History Refresh: clicking `#historyRefreshBtn` produced a second `GET /api/history` (1 before, 2 after the click) and re-rendered the list.
- Page-level horizontal overflow at 480: none (`documentElement.scrollWidth == clientWidth == 480`) on settings, models detail/community/files, active jobs, cache, mirror and history.

## Result summary

Visually confirmed fixed in head: RAM budget presets/stepper with correct highlight and disabled states; header action groups beside their content on Models detail, Local Cache, Mirror, History and Settings; community toolbar summary/filter grouped; files footer actions grouped with the primary action first; cache view toggle beside sort; job header actions beside the repository; long repository id bounded with a full-id `title`; History Refresh wired to a real request; visible keyboard focus on the RAM controls.

Still present (in both revisions unless noted): "Reset defaults" is clipped beyond the 480 px viewport by `#page-settings { overflow-x: hidden }`; the Models detail panel is 0 px wide at 480; the files footer actions overflow a very narrow content width (base clips Download selected, head clips Clear). No page-level horizontal overflow occurs in any captured surface.
