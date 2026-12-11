# Předávka: paralelní agent pro 1.0 (stav k 2026-12-11)

**Účel:** jedno místo, odkud může další agent nebo orchestrátor dotáhnout práci na paralelismu agenta do sloučení. Shrnuje, co vzniklo, co se ověřilo, co selhalo, co je otevřené a v jakém pořadí pokračovat.
**Větev a PR:** `agent/dev4/par-integration`, draft [PR #5850](https://github.com/crewship-ai/crewship/pull/5850). Záloha v `backup` (GitLab `development/crewship-work`).
**Navazuje na:** [STUDY-AGENT-FORK-PARALLELISM-1-0-2026-12-10.md](STUDY-AGENT-FORK-PARALLELISM-1-0-2026-12-10.md) (dále „studie“), [WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md](WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md) (dále „kontrakt“), [WEBHOOKS-AGENT-PARALLELISM-MEMORY-1-0-2026-09-10.md](WEBHOOKS-AGENT-PARALLELISM-MEMORY-1-0-2026-09-10.md), [QUEUE-MECHANISM-2026.md](QUEUE-MECHANISM-2026.md), [ADR-QUEUE-RIVER-SQLITE](../decisions/ADR-QUEUE-RIVER-SQLITE-2026-09-10.md).

---

## 1. Stav jednou větou

Varianta A je implementovaná a oponentura ji schválila jako směr: více lidí může zadávat práci jednomu agentovi a agent ji vyřizuje postupně z trvalé fronty napříč chaty (`queue_if_busy`). Tři blokery oponentury (červená CI, trvalá deduplikace, okno zápisu paměti) jsou opravené a sloučené do `par-integration` (2026-12-11). **PR #5850 zůstává draft**: čeká na zelenou CI nad novým headem, nezávislé review Codexu, operátorovu zkoušku na dev4 a zákaznickou zkoušku.

## 2. Rozhodnutí (platí)

| Rozhodnutí | Kdo, kdy | Poznámka |
|---|---|---|
| Rozsah 1.0 = varianta A (sériová trvalá fronta napříč chaty) | vlastník a oponentura, 2026-12-11 | Profil 1+1, fork, N>2 a slučování paměti jsou samostatné cíle (1.1) |
| Zůstáváme v Go nad SQLite WAL, bez Redisu, Postgresu, Temporalu a Rustu | studie §8, odpovědi vlastníkovi 2026-12-10 | River zamítnut v ADR |
| Vzor: trvalé provedení + jeden zapisovatel na klíč (Restate, Temporal, Durable Objects, LangGraph enqueue) | studie | Jednotkou serializace je konverzace, u fronty agent |
| Reálné T06/T07 na Codexu jsou brána pro **aktivaci 1+1**, ne pro sériovou frontu | oponentura 2026-12-11 | Neblokují ověření fronty |
| Garanci paměti buď uzavřít a prokázat T-F07, nebo ji v PR zúžit | oponentura 2026-12-11 | Uzavřeno pro paměť, transkript zbývá. Viz §5.3 |
| Všechno v jednom PR | vlastník | Studie i tento dokument jsou v PR #5850 |

## 3. Co je v PR #5850

**Fronta (mailbox)**
- `queue_if_busy` je opt-in na WebSocketu, na `POST /chats/start` (`202` + `queued_item_id`) a v CLI (`--queue-if-busy`). Bez něj zůstává původní `agent_busy`.
- Řádek fronty nese trvalé `agent_id`. Pořadí napříč chaty agenta drží rezervace mailboxu (`TryStartChat`). Zpráva se spouští jménem autora s uloženou autoritou (`encodeAuthority`, receipt bez původního přihlašovacího údaje).
- Probuzení: `WakeAgentMailbox(agentID)` po konci běhu, sweep každých 30 s jako pojistka (`StartCredentialWaitSweeper`), sonda přijetí ledgeru, `ClearAgentWait`.
- Práce na pozadí ustupuje čekajícím chatům, po 60 s má přednost (aging).
- Odmítnutí `server_capacity` (globální `max_concurrent_runs`) a `chat_session_busy`.
- `client_message_id`: trvalé potvrzení přijetí per chat, odesílatel a ID (7 dní), přežije převzetí, běh i restart (§5.2).
- Událost `ws.MessageQueued`, `SubmitResult.Queued/QueuedItemID`, `held_reason` ve webu a CLI.
- CLI: `crewship chat queue list | remove | send-now`.
- Migrace `20261210232124_chat_start_queued_item.sql` a `20261210232205_chat_queue_agent_mailbox.sql` jsou aditivní.

**Paměť**
- Všichni zapisovatelé (chat, rutiny, legacy assignments, konsolidátor) jdou přes `memory.Mutate` s fencingem leasu a autority (`SetDefaultRecoverAuthority`). Autorita se kontroluje po zápisu a fsync dočasného souboru, těsně před renamem, s rezervou leasu 5 s (§5.3).
- Běhy mimo ledger už nedostávají při zápisu paměti `403`.
- Celkový limit ledgeru se odvozuje z `max_concurrent_runs`.
- `AddUserEntry` zapisuje každou položku jako vlastní revizi (`RecordVersion: true`).

**Dokumentace, data, testy**
- Průvodce `multi-user-chat.mdx`, runbook, regenerované OpenAPI, fragmenty `changelog.d/5850-*.md`.
- Demo scénář `chat_mailbox` (`internal/api/demo_mailbox_scenario.go`, ověřovač `cmd/crewship/cmd_seed_dataset_mailbox.go`, sdílené adresy `cmd/crewship/seeddata/team_chat.go`).
- Akceptační testy: `cmd/crewship/acceptance_chat_mailbox_serial_test.go`, `e2e/acceptance/prd/agent-mailbox.acceptance.ts`, Playwright `e2e/chat-v5/chat-v5.spec.ts` (fronta, Stop).

**Klíčové commity:** `5ba4940e3` (konec nočního swarmu), `b3bef39b7` (demo scénář), `584c88a1f` (restart, otestovaný balíček), `0d86483d3` (changelog), `422c6b6ea` (studie a tento dokument), `314a290f0` (opravy CI + merge `origin/main`), `7a1fab89d` (okno zápisu paměti, T-F07), `4f69b56fb` (trvalá deduplikace), `070b360c0` (stabilizace restartového testu).

## 4. Co se ověřilo a co ne

| Ověření | Výsledek |
|---|---|
| Cílené Go testy na Macu: `chatqueue`, `work`, `chatbridge`, `ws`, `memory`, `consolidate` celé, cílené `api`, `server`, `sidecar`, `orchestrator`, `cmd/crewship` | prošlo |
| Linux přes `crew-ci test-one`: chatbridge (28 testů fronty), chatqueue (51), work (350), memory (101), restart resolveru | prošlo |
| Upgrade z `origin/main` na plně naplněné databázi, obě migrace za desítky ms | prošlo |
| Živě na `--no-docker` serveru: restart, CLI `--queue-if-busy`, WebSocket fronta | prošlo |
| Demo scénář s frontou v plném seedu | po opravě `b3bef39b7` prošlo. Bez Dockeru ale položky nezůstanou ve stavu „čeká na agenta“: agent je volný, běhy selžou na provisioningu a fronta se pozastaví. Je to očekávané. |
| Balíček macOS `584c88a1f`: SHA-256 `de51ccce69ef29ccf23062cc261b85352f78a91d28693d39f08a21d5f65a7d1d`, verze hlásí čistý commit, `/readyz` 200 za 4 s | prošlo (ručně) |
| `crew-ci package-dev4` | sestavení prošlo, krok ověření padá na Pythonu 3.9 (`tarfile.extractall(filter=)`). Je to chyba nástroje. |
| CI na PR #5850 (head `0d86483d3`) | červená, rozbor a opravy v §5.1 |
| Po sloučení oprav (`070b360c0`) na Macu: `go build ./...`, `go vet`, OpenAPI beze změny, golangci-lint 0 nálezů; celé `chatbridge` (8× za sebou), `chatqueue`, `memory`, `ws`, `work`, `consolidate`; cílené `database`, `api`, `cmd/crewship` | prošlo |
| Linux `crew-ci test-one` na větvích oprav: chatbridge férovost (11), memory T-F07 a fencing (30 + 89), api T-F07 (19), deduplikace chatqueue/chatbridge/ws/api/database/CLI | prošlo |
| CI nad novým headem | **spuštěno, výsledek doplnit** |
| Playwright lokálně | nespuštěno |
| Kontejnery na dev4, upgrade přes Homebrew | čeká na operátora |
| Zákaznická zkouška dev1–3 (`crew-client-test`) | čeká, spouští se z M6-2 |
| T06/T07 se skutečnými agenty | čeká, jen jako brána pro 1+1 |

## 5. Blokery před „ready“ (pořadí práce)

### 5.1 Červená CI

Běh [48709430524](https://github.com/crewship-ai/crewship/actions/runs/48709430524) a inventory [48709424546](https://github.com/crewship-ai/crewship/actions/runs/48709424546).

**Stav: všechny položky opravené ve větvi `agent/dev4/pz-ci` a sloučené.** Lint: odstraněn zbytečný příznak. Férovost: **skutečná chyba v produktu** (20 z 60 běhů selhalo na starém kódu s `-race -cpu 1,2`); uvolnění chatu se teď rezervuje pro čekající `Acquire` (`agent_run_lock.go`, `FreeForMailbox`), 0 z 50 selhání po opravě a test je přísnější. Playwright: zastaralý test, kontrakt v `multi-user-chat.mdx` říká, že web posílá `queue_if_busy` vždy. Registr PRD: požadavek přejmenován na `T-F01.agent.mailbox.serial-queued` a zařazen jako diagnostický (povinný seznam je brána Craft/Artifacts; když má být povinný, potřebuje druhého člověka v gate běhu, rozhodnutí vlastníka). Inventory guard: větev zaostávala za `main` o #5844 (19 řídicích souborů), vyřešeno běžným merge `origin/main`, admin dispatch není potřeba. Po sloučení se ještě objevil nestabilní úklid v `TestAgentMailbox_RestartAfterSuccessfulRunKeepsQueueQueued` (1 z 8 běhů balíčku), opraveno v `070b360c0`.

Původní rozbor:

| Kontrola | Příčina | Typ | Co udělat |
|---|---|---|---|
| Go Lint | `internal/chatbridge/mailbox_surface_test.go:417:5: ineffectual assignment to held (ineffassign)` | naše chyba | odstranit zbytečné přiřazení |
| Go test (shard 5) | `TestAgentMailbox_AssignmentWaiterNotStarvedByChatMailbox`: `mailbox_surface_test.go:555: all 3 queued chats ran before the waiting assignment got the agent`. Lokálně a na `crew-ci` prošel. | regrese nebo časově citlivý test, **nerozlišeno** | Spustit opakovaně (`-count=50 -race`) a pod zátěží. Když selže, je to skutečná chyba férovosti (aging 60 s / ledger-wait) a opravuje se kód, ne test. Test nesmí ztratit význam. |
| Playwright PR subset | `e2e/chat-v5/chat-v5.spec.ts:366`: čeká 1 odeslání s `queue_if_busy: true`, dostal 2. Web teď posílá `queue_if_busy: true` i u první zprávy, když agent neběží. | nesoulad webu a testu | Rozhodnout kontrakt: posílat `queue_if_busy` vždy (server ho bez běhu ignoruje), nebo jen při běžícím tahu. Podle toho upravit web, nebo test. Pozor, test dál ověřuje, že Stop pozastaví zbytek fronty. |
| Frontend test types and artifact security | `e2e/acceptance/prd/report.test.mjs:286`: `not required: B.agent.mailbox.serial-queued (agent-mailbox.acceptance.ts)`. Nový akceptační požadavek není zapsaný v seznamu povinných PRD požadavků. | naše chyba | Doplnit `B.agent.mailbox.serial-queued` do registru požadavků, který report test čte. Nejdřív ověřit, kde registr leží (`e2e/acceptance/prd/`). |
| Frontend Test, CI Result | souhrnné, padají kvůli předchozím | — | znovu po opravách |
| CI Inventory Guard / inventory | „control changes require a separate administrator dispatch“. V diffu nejsou soubory `.github/`, ani zjevné řídicí soubory. | **nezjištěno** | Stáhnout artefakt `ci-inventory-48709424546-1` a zjistit, který soubor guard považuje za řídicí. Případně požádat správce o dispatch. |
| (šum) | `pnpm install` přes 8 minut, stahování prohlížeče | infrastruktura | znovu spustit |

### 5.2 Deduplikace po převzetí zprávy (bezpečné opakování) — hotovo, sloučeno

**Problém (oponentura, potvrzeno):** Deduplikace podle `client_message_id` držela jen, dokud řádek čekal ve frontě. Opakované odeslání po vyzvednutí položky (nebo po přímém tahu) spustilo druhý tah a mohlo zopakovat nástroje s vedlejšími efekty.

**Řešení:**
- Tabulka `chat_send_acceptances` (migrace `20261211121942_chat_send_acceptances.sql`), primární klíč `(chat_id, user_id, client_message_id)`, stav `pending | accepted`, `queued_item_id`, `message_id`. Kaskáda se smazáním chatu, bez FK na `users` (mazání řeší GDPR erase, klíč `chat_send_acceptances_removed`). Záloha: `IntentExcludeRuntime`.
- Odeslání s ID si nejdřív vezme rezervaci (`pending`, `ReserveSend`). Socket a `SubmitChatMessage` ji berou před kontrolou fronty a před zámkem osoby, bridge pro ostatní volající. Rezervace se stane přijetím ve stejné transakci jako vložení do fronty (`EnqueueItem` s `Reservation`), nebo těsně před uložením lidského tahu u přímého běhu (`AcceptReservedSend`, pád mezi tím znamená „přijato“, ne dvojí běh). Odmítnutí bez uložení rezervaci uvolní. Restart maže jen `pending` (`RecoverQueueAfterRestart`).
- Když se položka fronty uloží do přepisu, `DeleteSaved` v jedné transakci smaže řádek fronty a zapíše `message_id` do přijetí.
- Opakování vrátí `*ws.MessageAlreadyAccepted`: socket `message_accepted` (`duplicate: true`, `status` `saved | removed`, `message_id`, `item_id`), nebo `message_queued` s `duplicate: true`, dokud originál čeká. `POST …/chats/start` odpoví originálem s `duplicate: true` (`200 sent`, `202 queued`, `409 queued_removed`, `409 in_progress`). CLI `crewship run --chat X --client-message-id ID` skončí s „already accepted“ a kódem 0.
- Souběh: druhá kopie čeká v procesu na vyřízení rezervace první (nejvýš 30 s, pak `ErrSendInProgress`) a dostane duplicitní odpověď. Stejné ID jiného odesílatele nebo v jiném chatu se nededuplikuje; unikátní index fronty je nově `(chat_id, user_id, client_message_id)`.
- Retence 7 dní v hodinovém průchodu `StartChatStartRetention`; záznam, jehož položka ještě čeká ve frontě, zůstává.
- Web: ID zprávy se drží přes reconnect (`createClientMessageIds`), `message_accepted` i duplicitní `message_queued` se berou jako úspěch.

**Testy:** `internal/chatqueue/acceptances_test.go` (před převzetím, po převzetí, po uložení, po odebrání, rezervace, souběh, jiný odesílatel, znovu otevřená databáze, retence), `internal/chatbridge/send_dedupe_test.go` (přímý tah po dokončení, během běhu, fronta po převzetí a po dokončení, restart, souběžné kopie přímo i do fronty, jiný uživatel, odmítnutí uvolní ID), `internal/ws/send_dedupe_test.go`, `internal/api/chat_start_test.go` (`DuplicateClientMessageID`), `internal/database/migrate_chat_send_acceptances_test.go`, CLI `cmd/crewship/run_queue_test.go`, web `hooks/__tests__/use-chat.message-queued.test.ts`.

**Zbývá:** ověření přes `crew-client-test` a v Playwright; druhá kopie mimo tento proces (více serverů nad jednou databází) by na `pending` rezervaci čekala jen dotazováním, což jedna instalace nepotřebuje.

### 5.3 Okno v garanci zápisu paměti (T-F07)

**Problém (oponentura, potvrzeno v kódu):** `internal/memory/mutate.go` kontroluje autoritu v kroku 8a (`req.Authorize(ctx)`) a teprve potom volá `file.write(effective)`. Ten zapíše dočasný soubor, udělá fsync, přejmenuje ho a udělá fsync adresáře. Mezi kontrolou a přejmenováním může vypršet lease. Komentář v kódu okno sám přiznává („What remains is the window between this check and the rename“).

**Volby:**
1. **Uzavřít:** rozdělit `file.write` na `prepare` (temp, zápis, fsync) a `publish` (rename, fsync adresáře). Kontrolu autority přesunout mezi ně, aby mezi kontrolou a přejmenováním nebyl žádný I/O kromě samotného rename. K tomu lease s rezervou (odmítnout, když do expirace zbývá méně než N sekund). Dokázat to T-F07: hooky `after_authorize`, `before_rename`, SIGSTOP/SIGCONT, rozlišit publikaci těsně před expirací (projde) a po ní (odmítne se).
2. **Zúžit:** v PR, changelogu a dokumentaci nepsat „every memory write is fenced“. Napsat přesně, co platí: autorita se kontroluje bezprostředně před publikací, zbývá okno jednoho zápisu a fsync. Sériovou frontu pak vydat samostatně.

Doporučení: volba 1 je malá změna v jednom souboru a odpovídá závěru oponentury. Pokud se nestihne, použít volbu 2 a titul PR přejmenovat (dnes „…and fence every memory write“).

**Stav 2026-12-11: volba 1 je hotová a sloučená (větev `agent/dev4/pz-memory-window`).**

- `durable_write.go`: zápis je rozdělený na `prepare` (temp soubor, zápis, fsync, close) a `publish` (rename, fsync adresáře). Temp soubor se maže na každé cestě, která nekončí renamem. Stavy intentu se nemění.
- `mutate.go`: pořadí je intent → `prepare` → hook `after_prepare` → kontrola autority (fence) → hook `after_authorize` → rename. Po kontrole už následuje jen rename. Odmítnutí fence smaže temp soubor a intent označí `conflicted`. Nedostupná autorita (`ErrAuthorityUnavailable`, zrušený kontext, deadline) zůstává retryable a intent zůstává `intent`.
- Recovery (`mutate_ledger.go`) dělá totéž: autoritu ověří před čtením blobu (fenced intent se vyřeší i bez blobu) a znovu po `prepare`, těsně před renamem.
- Lease s rezervou: `memory.DefaultPublicationLeaseMargin` = 5 s, `memory.LeaseValidForPublication`. `authorizeRun` (`internal/api/memory_mutation.go`) odmítne lease, kterému zbývá ≤ 5 s. Expirace leasu se kontrolovala i dřív, chyběla jen rezerva. Lease trvá 60 s a obnovuje se po 10 s, zdravý běh na rezervu nenarazí.
- T-F07: `internal/memory/mutate_tf07_test.go` (ztráta autority mezi kontrolou a publikací, mezi publikací a potvrzením, po potvrzení; pád před fence; fence v recovery; hranice leasu na falešných hodinách; čtenáři prompt, `memory.read` a FTS; recovery po restartu) a `internal/api/memory_mutation_tf07_test.go` (skutečné `authorizeRun` přes HTTP, hodiny se posunou mezi kontrolou oprávnění a fence).

**Co platí:** zápis paměti přes Crewship se publikuje jen pod autoritou ověřenou po veškerém I/O kromě samotného renamu, a ta autorita má v okamžiku kontroly ještě aspoň 5 s leasu. Zápis bez autority se nepublikuje, čtenáři ho nevidí a recovery ho nedokončí.

**Co zbývá (přesně):**
- Revokace, která nečeká na lease (cancel, nové přidělení, ukončení pokusu), zapsaná do SQLite v okamžiku mezi fence a renamem: ten jeden rename projde a zápis se potvrdí jako zápis toho běhu. Okno je jeden syscall `rename`, ne zápis a fsync.
- Rename trvající déle než rezerva 5 s (zaseknutý disk, SIGSTOP procesu serveru přesně mezi fence a renamem) může publikovat po expiraci leasu. SIGSTOP/SIGCONT varianta T-F07 na skutečném procesu není automatizovaná, test používá hooky a falešné hodiny.
- Cesta `DeniedWrite` (rootless Podman, zápis přes kontejner crew) má po fence místo renamu volání do kontejneru, tedy delší okno než jeden rename.
- Transkript JSONL fencing nemá. Nejde přes `Mutate`: `conversation.Store.Append` zapisuje host (chatbridge, orchestrátor) jako `O_APPEND` řádek do `conversations/<chat>.jsonl` bez temp souboru, renamu a kontroly leasu nebo generace. Fsync dělá `SyncSession` před spuštěním běhu a periodický `Flush`. Zrcadlo `conversation_messages` (FTS) se plní po zápisu do JSONL. Fencing transkriptu je samostatná práce.
- Zápisy uvnitř kontejneru mimo Crewship (shell agenta) fence nevidí, chrání je revokace capability a ukončení runtime.

PR tedy může tvrdit „memory writes through Crewship are fenced at publication“, ne „every memory write is fenced“ bez výhrad.

### 5.4 Menší otevřené body

- `held_reason` pro zprávu čekající na obnovu session (`session_recovering`) chybí.
- Web nezobrazuje text důvodu `chat_session_busy`.
- Po restartu se nedostupný resolver zkouší znovu každých 5 s bez horní meze (`resolverRetryDelay`, `resolverUnreachable` v `internal/chatbridge/chat_queue.go`). Přidat backoff nebo limit a po něm pozastavit s důvodem.
- Boot wake (`wakeWaitingMailboxes`) pořád běží dřív, než HTTP server naslouchá. Oprava `584c88a1f` to toleruje, nepřesouvá to. Čistší je navázat na hook připravenosti serveru, pokud vznikne.
- Demo: při opakovaném spuštění scénáře se `demo-mailbox-paul-1` zařadí za pozastavený `paul-2`, takže se pořadí obrátí. Po §5.2 se zprávy, které už proběhly, při opakovaném spuštění znovu nezařadí (přijetí podle `client_message_id` platí 7 dní); obrácené pořadí zůstává jen pro položky ještě ve frontě.
- Vlastník a admin vidí frontu cizího soukromého chatu. Je to záměr a stejné pravidlo platí pro přepis (`internal/chataudience/audience.go:40-41`), branch ho nemění. Chybí ale dokumentace v `docs/security/rbac.mdx` a auditní záznam u čtení běžného soukromého chatu vlastníkem. To je samostatné téma mimo PR.
- Opravit `crew-ci package-dev4` pro Python 3.9 na Macu (`extractall(filter="data")` až od 3.12 / backportů). Patří do infrastruktury.

## 6. Mimo 1.0 (cíle 1.1)

Profil 1+1 na `CODEX_CLI` (brána: reálné T06/T07), fork jako životní cyklus nad ledgerem, N>2 souběžných běhů, čtení potvrzené revize paměti na hranici tahu, klíčované operace paměti, kurátor a slučování paměti (sémantické konflikty rozhoduje člověk), měření zápisové propustnosti SQLite (T-F13). Detail ve studii §6 a §7.

## 7. Nasazení a ověření mimo kód

**Operátor (dev4):**
- `scripts/crewship-environment apply dev4` s balíčkem `~/Library/Caches/crewship-dev4/packages/crewship-584c88a1f7bcf09384912ce879f6f6fcae3ff263-darwin-arm64.tar.gz` (SHA-256 výše). Po opravách z §5 je potřeba nový balíček z nového headu.
- Ověřit:
  - Dva lidé píšou stejnému agentovi současně s `--queue-if-busy`. Druhá zpráva se zařadí do fronty a sama se spustí.
  - Po restartu služby čekající chat pokračuje a nezůstane pozastavený.
  - `apply dev4 upgrade-test` (Homebrew).

**Vlastník nebo agent na M6-2:** `crew-client-test` na dev1, dev2 i dev3 nad finálním commitem. Do PR jen „customer install test passed on Docker, rootful and rootless Podman“.

## 8. Postup pro orchestrátora

1. Pracovat ve worktree `~/Development/Crewship/dev4/worktrees/crewship/par-integration` (větev `agent/dev4/par-integration`). Stash „fix-agent-wip“ ignorovat. Nic nepřepisovat, žádný force-push. Po případném rebase použít novou větev `agent/dev4/par-integration-2` a nový PR.
2. §5.1: hotovo (`agent/dev4/pz-ci`, sloučeno). Při další změně řídicích souborů v `main` znovu sloučit `origin/main` (inventory guard).
3. §5.3: hotovo (`agent/dev4/pz-memory-window`, sloučeno). Transkript JSONL zůstává otevřený.
4. §5.2: hotovo (`agent/dev4/pz-dedupe`, sloučeno).
5. Push na `backup` i `origin`, počkat na zelenou CI. Na Macu jen cílené testy, nejvýš jedna těžká úloha (`go test ./...` ne).
6. Nový balíček (`crew-ci package-dev4`, ověření ručně kvůli §5.4) a předat operátorovi plné SHA, cestu a seznam z §7.
7. `crew-client-test` přes M6-2, nezávislé review, teprve potom „ready“.

## 9. Ostatní větve slotu dev4 (inventura 2026-12-11)

Prošlo se všech 89 záloh `backup/agent/dev4/*`. `main` slučuje squashem, proto se obsah porovnával po řádcích a podle PR, ne podle počtu commitů. Nic se nemazalo.

| Třída | Počet | Větve |
|---|---|---|
| V PR #5850 | 26 + 3 | `par-*`, `px-*`, `pq-*`, `pd-*`, `pf-*`, `agent-fork-study` (studie je v PR jako identická kopie) a opravné `pz-ci`, `pz-memory-window`, `pz-dedupe` |
| Sloučeno v `main` | 17 | mimo jiné `harbor-ui`, `main-calib`, `devcontainer-volume-scope` (#5721), `provision-*` (#5781, #5783), `sheet-coedit` (#5696). Některé prošly cizím PR po zavření vlastního: `sheet-write-speed`, `sheet-run-diagnostics`, `run-timeout-sheet`, `demo-agent-timeout`, `seed-agent-timeout` (#5738), `symlink-protected-files` (#5739), `env-refs-reveal` (#5737), `demo-seed-ci-fix` (#5720) |
| Nahrazeno novější větví | 44 | celý starý Sheet/GridCraft stack (`craft-int` až `craft-int-17`, `gridcraft-mcp*`, `sheet-realtime*`, `sheet-server-on-base*`, `sheet-agent-formulas*`, `sheet-pilot-int*`) je v `main` přes #5696; `word-native-mcp*` je obsažen v `sheet-session-2026-11-29`; starší iterace `run-timeout-reason`, `chat-run-audit`, `sheet-coedit-audit`, `sheet-coedit-preflight` |
| **Nesloučený zbytek** | **2** | viz níže |

**Zbytky (rozhoduje vlastník):**
1. **`sheet-session-2026-11-29`** (PR #5701 zavřený, 29. 11.): asi 8,6 tis. řádků ve 137 souborech. Obsahuje nativní editaci Wordu v chatu (cca 3 tis. řádků), dvě opravy GridCraft patche (zděděné styly a řídké buňky, vstup Name Boxu) a čtyři rozpracované Sheet položky (formátování s Undo, kontrola závislostí vzorců před cache, sdílená kontrola sešitu při uložení, obnova editačního přístupu). Na `main` se čistě neaplikuje. Doporučení: ponechat jako referenci a stavět znovu z čerstvého `main`. Word podle vlastníka patří pod kontrakt real-time spolupráce. U GridCraft oprav nejdřív ověřit, jestli je nemá už GridCraft 0.20.0 (#5814). Soubory `wip/*.patch` do produktu nepatří.
2. **`mooring-registry`** (bez PR, 28. 11.): 12 commitů, asi 1,1 tis. řádků. Registr Craft profilů podle pinu (aplikace, revize, engine, editor), oddělení registrace od kvalifikace zápisu, stará historie s původním profilem editoru. Na `main` se čistě neaplikuje. Doporučení: nejspíš zastaralé, protože `main` má vlastní registr (`internal/craftapps/registry.go`, #5820) a kvalifikaci páru engine/editor (#5814). Pokud je registr podle pinu pořád potřeba, napsat znovu z `main`.

**Drobnosti:** `sheet-touched-header` má test pro escapovanou hlavičku (`native-document-client.test.ts`), který v `main` chybí. Hodí se do libovolného dalšího PR. Česká zpráva o timeoutu z `run-timeout-reason` se do `main` nedostala, `main` hlásí limit jinak.

**`harbor-ui`:** aktivní worktree jiného agenta, drží port 3001 (ui.dev4). Nesahat.

## 10. Co se během práce nepovedlo a poučení

- **Rešerše:** dřívější výzkum nebyl v GitLabu (glab vracel 401), ale v historii GitHubu (`WEBHOOKS-AGENT-PARALLELISM-ANNEX.md`, commit `1a0116796`).
- **První verze studie** vycházela ze špatného adaptéru (Claude místo `CODEX_CLI`). Oprava v revizi 2. Poučení: ověřit výchozí adaptér agenta v kódu před analýzou.
- **První build workflow** kolidoval s velkým swarmem. Byl zastaven a jeho WIP zůstal ve stashi „fix-agent-wip“. Poučení: neplánovat opravné kroky do běžícího swarmu nad stejnými soubory.
- **Audit našel pět blokerů první implementace:**
  - 502 při první zprávě do fronty
  - ledger-busy se nezařadil do fronty
  - chybělo opt-in
  - ztracené probuzení a dvojí převzetí
  - 403 paměti pro běhy mimo ledger
  
  Následná review našla 17 a pak 9 problémů. Všechny byly skutečné. Poučení: u souběhu vždy samostatné adversariální review proti kontraktu.
- **Při integraci padaly:** YAML tag guard (`c03d06b3b`), drift OpenAPI (`6c3e93b4f`) a zastaralý vitest (`5ba4940e3`). Poučení: po sloučení paralelních větví vždy znovu vygenerovat OpenAPI a projet guardy.
- **Demo scénář** selhal živě ze tří důvodů: špatná přípona e-mailu, sloučené revize paměti a chybějící autorita řádků. Unit testy to nezachytily. Poučení: demo data ověřovat živým seedem.
- **Živý restart** odhalil chybu, kterou zavedla sama větev: boot wake před HTTP serverem pozastavil všechny čekající chaty. Opraveno v `584c88a1f`.
- **CI na PR** našla problémy, které lokální cílené běhy nezachytily: lint testů, registr PRD a skutečnou chybu férovosti, která se projevila jen při pomalém plánování (`-cpu 1,2`). Poučení: spustit `golangci-lint` na změněné balíčky a frontendový `report.test.mjs` před otevřením PR, testy souběhu pouštět s `-race -cpu 1,2 -count=N` a větev před PR sloučit s čerstvým `origin/main` (inventory guard).
