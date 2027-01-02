# Studie: paralelní agent — fork, souběžní uživatelé a sloučení paměti (1.0)

**Datum:** 2026-12-10
**Stav:** návrh k rozhodnutí vlastníka (revize 4: druhé kolo oponentury schválilo jako podklad pro rozhodnutí, vypořádání na konci)
**Základ:** kód ověřen nad `origin/main` `8b719b4f9` (revize 2 nad `ce48055b1`). Citace kódu v revizi 3 jsou znovu ověřené přes `git show origin/main:<cesta>`. Rešerše konkurence proběhla 2026-12-10 v pěti směrech: kód Crewship, primitiva forku, souběžní uživatelé, slučování paměti a runtime Go/Rust.
**Navazuje na:** [WEBHOOKS-AGENT-PARALLELISM-MEMORY-1-0-2026-09-10.md](WEBHOOKS-AGENT-PARALLELISM-MEMORY-1-0-2026-09-10.md) (dále „rozhodovací PRD“), [WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md](WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md) (dále „kontrakt“) a [ADR-QUEUE-RIVER-SQLITE-2026-09-10](../decisions/ADR-QUEUE-RIVER-SQLITE-2026-09-10.md).

U tvrzení, která rešerše nepotvrdila z primárního zdroje, je uvedeno **neověřeno**. Kde studie navrhuje odchylku od uzavřeného rozhodnutí PRD nebo kontraktu, říká to výslovně a označuje ji jako **návrh změny ADR**.

---

## 1. Shrnutí a doporučení

1. **Pro 1.0 doporučujeme dokončit kontrakt, ne ho rozšiřovat.** Nejdřív trvalá fronta napříč chaty v sériovém režimu. Profil 1+1 (jeden chat a jeden background na agenta) na `CODEX_CLI` zapnout až po reálných T06/T07 na Codexu, jak určuje kontrakt[^k1]. Doklad o jejich úspěchu jsme nenašli. Fork, N>2 a kurátor paměti patří do 1.1. **Tento odklad vyžaduje rozhodnutí vlastníka (rámeček níže).**
2. **„5 lidí najednou“ řeší v 1.0 trvalá fronta napříč chaty agenta, ne N paralelních běhů.** Dnes zpráva druhého až pátého chatu dostane `agent_busy`. V soukromém chatu se uloží jako „not run“ a čeká na ruční „Send again“. Ve skupinovém chatu se neuloží vůbec (§3.2). Kontrakt přitom požaduje, aby čekala. Tohle je nejlevnější a nejdůležitější oprava.
3. Jednotkou serializace je **konverzace**. Všechny zkoumané systémy s doloženou bezpečností drží nejvýš jeden aktivní tah na konverzaci. Liší se politikou vstupu (queue, steer, merge).
4. **Paměť v 1.0:** garantovaný profil `Mutate` ve výchozím stavu, všichni zapisovatelé přes `Mutate`, CAS a konflikt viditelný uživateli v UI. Žádné automatické sémantické slučování. Odpovídá to rozhodovacímu PRD §5 a §7.
5. **Paměť v 1.1:** čtení potvrzené revize na hranici tahu, vlastní nepotvrzené změny běhu a klíčované operace pro adresovatelná fakta. Op-log s kurátorem zůstává výzkum. Návrh změny ADR přijde až po T-F06, T-F14 a T-F19. Sémantické konflikty rozhoduje člověk.
6. **Fencing slibujeme jen tam, kde zápis jde přes Crewship.** Má mít jediný bod publikace, kde se ověří autorita pokusu včetně platnosti leasu a který respektují čtenáři i recovery (§6.7). Nástroje CLI uvnitř kontejneru Crewship nevidí. Ochranou je revokace capability běhu a tvrdé ukončení runtime, ne SQL transakce.
7. **Fork v 1.1** jako samostatný životní cyklus nad ledgerem: trvalá identita rodiče a dítěte, uvolnění slotu, doručení výsledku a nový běh rodiče. Využije stropy delegace, ale ne `assign` na sebe (dnes se odmítá) ani `WORK_CREATED` (není obecný join, §6.3). Výchozí kontext forku zůstává otevřený do měření (brief proti plné historii).
8. Jádro zůstává v Go nad SQLite WAL. Rust ani CRDT pro 1.0 nedoporučujeme. Zápisovou propustnost SQLite je ale nutné změřit (T-F13) dřív, než se architektura 1.1 uzavře.
9. Otevřené rizikové body mimo techniku: podmínky předplatného při obsluze víc lidí z jednoho loginu a právo na výmaz proti append-only logu.

> **ROZHODNUTÍ VLASTNÍKA: rozsah 1.0**
>
> Pokud „5 lidí najednou“ znamená **5 současně generovaných odpovědí**, fronta to nesplní. Pět lidí se dostane na řadu bez ztráty zprávy, ale odpovědi vznikají za sebou. Odklad tohoto požadavku, forku a slučování paměti do 1.1 je změna rozsahu a rozhoduje o ní vlastník.
>
> **Varianta A (doporučená).** 1.0 = trvalá fronta napříč chaty v sériovém režimu (agent celkem ≤1). Profil 1+1 až po reálných T06/T07 na `CODEX_CLI`. Garantovaný profil paměti. Souběžné odpovědi, fork a slučování paměti v 1.1. Riziko: vlastník dostane pořadí, ne souběh. Při dlouhém tahu čeká pátý člověk na čtyři odpovědi před sebou.
>
> **Varianta B.** N souběžných chat slotů na agenta už v 1.0. Předpoklady: reálné T06/T07 na Codexu a jejich rozšíření na N, výsledek T-F13 (zápisy SQLite), měření CPU a RAM kontejneru crew, ověřené limity a podmínky providera (§6.6), izolace `/workspace` mezi chaty, fencing publikace paměti a transkriptu (§6.7), garantovaný profil paměti s viditelným konfliktem a hotová fronta pro chvíli, kdy je N slotů plných. Riziko: kontrakt počítá s 1+1, B je jeho změna. Termín 1.0 je s B nepravděpodobný a souběžné zápisy paměti v 1.0 nemají ověřený merge.
>
> Doporučení zůstává **A**. Fronta je i pro B povinná, takže práce na A se neztratí.

---

## 2. Cíl a požadavky

### 2.1 Cíl (slova vlastníka, parafráze)

Agent se umí rozdělit na N paralelních kopií nebo se zduplikovat. Kopie mají stejnou paměť, historii, přístup, nástroje a skills. Funguje to v routines i v chatu. S jedním agentem může mluvit 5 lidí najednou. Paměť z paralelních kopií se sloučí do jedné pravdy. Paralelismus nesmí ztrácet práci ani paměť. Cíl je release 1.0, rychle a výkonně.

### 2.2 Pojmy

| Pojem | Definice v této studii |
|---|---|
| **Instance** | Další běh téhož agenta v **jiné** konverzaci. Typický případ: 5 lidí ve vlastních chatech. Nevrací výsledek nikomu jinému. |
| **Fork (rozdělení)** | Z jednoho běhu (rodiče) vznikne N dětí se snímkem kontextu. Děti pracují paralelně a vrátí jeden strukturovaný výsledek. Rodič je spojí (join). Děti jsou efemérní. |
| **Duplikát (větev konverzace)** | Nová trvalá konverzace ze snímku historie do zvoleného bodu. Odpovídá Letta `conversations.fork` nebo Codex „Branch chat“. Pokračuje samostatně a nic nevrací. |
| **Stejná paměť** | Jedna kanonická paměť na scope (agent, crew, osoba) s revizí. Kopie čte aktuální stav. Zapisuje jen přes `Mutate`. Paměť se pro zápis nekopíruje. |
| **Stejná historie** | **Snímek vyřešeného pohledu** na transkript rodiče na hranici tahu: viditelné řádky po aplikaci supersede, zaznamenaný jako kopie, ne odkaz. Rozpracovaný trace nástrojů rodiče se nepřenáší (Crewship ho nečte, kontinuitu drží sám, §3.1). Po forku se historie nesynchronizuje. |
| **Stejný přístup, nástroje, skills** | Stejná verze konfigurace agenta, policy (approval mode, hooks, tool allowlist), skills, MCP a credentials. Vše je **zmražené při startu běhu** a uložené jako `config_version`. |
| **Chat** | Konverzace s lidmi. Jeden chat může mít víc účastníků. |
| **Routines** | Plánovaná nebo background práce bez živého člověka v tahu. |
| **Jedna pravda** | Pro každý scope existuje právě jedna kanonická verze paměti. Kdo commitoval a z jakých operací, je dohledatelné. |

### 2.3 „Bez chyby“ jako měřitelné invarianty

| ID | Invariant | Jak se měří |
|---|---|---|
| INV-1 | **Přijatý vstup se neztratí.** Zpráva nebo trigger dostane trvalý záznam se `seq` dřív, než klient dostane potvrzení. Odmítnutí `agent_busy` bez fronty je porušení. | Test zvlášť dokládá, co server přijal a co potvrdil. Kill -9 po ack: potvrzená zpráva je v DB a zpracuje se, nebo je viditelně pozastavená. Ztracený ack a nové odeslání se stejným `client_message_id` nevytvoří druhou zprávu. Nepřijatá zpráva dostane výslovné odmítnutí a zůstane rozepsaná v klientovi. |
| INV-2 | **Potvrzený zápis paměti se neztratí.** Operace potvrzená přes API Crewship je buď v kanonické paměti, nebo ve stavu `conflicted` či `pending_review` viditelném uživateli. | Audit: potvrzené = applied + conflicted + pending + rejected s důvodem. |
| INV-3 | **Žádný tichý přepis.** Replace projde jen přes CAS proti revizi, kterou autor četl. | Souběžný replace: přesně jeden commit, ostatní mají viditelný konflikt. |
| INV-4 | **Deterministický merge (jen pokud se zavede op-log a kurátor, §6.4).** Stejná báze a stejný log operací do watermarku dají stejný výsledek. Výstup LLM kroku se uloží jako changeset před aplikací. Replay ho použije znovu a LLM nevolá. | Dvojí replay po pádu dá byte-identický výsledek. Výjimka: data smazaná podle INV-9. |
| INV-5 | **Idempotentní replay.** Opakovaný spawn, operace, výsledek nebo side effect se stejným klíčem nic nezdvojí. | Retry s injektovanými pády: počty dětí, záznamů a efektů se nemění. |
| INV-6 | **Fencing zprostředkovaných commitů.** Každý commit, který jde přes Crewship (transkript, paměť, výsledek, outbox), se po ztrátě leasu odmítne (`stale_generation`). Po ztrátě leasu se běhu odvolá capability (bearer sidecaru a host endpointů) a runtime se tvrdě ukončí. Shell a nástroje CLI uvnitř kontejneru tím **nejsou** fencované. | SIGSTOP/SIGCONT starého workeru: žádný zápis přes API Crewship a žádné volání MCP ani sidecaru neprojde. |
| INV-7 | **Omezené zdroje.** Počet běhů, dětí forku, tokenů, peněz a času má horní mez vynucenou **před** startem. | Žádný běh nezačne bez rezervace v ledgeru a rozpočtu. |
| INV-8 | **Provenance.** Kanonický fakt odkazuje na agenta, konverzaci, run, autora a `recorded_at`. | Každý řádek kanonické paměti se dá dohledat k operaci. |
| INV-9 | **Výmaz má přednost před historií.** Na žádost o výmaz se osobní údaje odstraní z kanonické paměti, logu operací, changesetů, transkriptů forků a snímků v HOME runů. Replay po výmazu je deterministický nad tombstonem, ne nad původním obsahem. | Test T-F17. |

„Exactly-once“ uvnitř Crewshipu znamená at-least-once vykonání plus idempotentní zápis. Externí efekty mají stav `unknown` a reconciliaci. Exactly-once vůči cizím službám neslibujeme, stejně jako rozhodovací PRD §3.

---

## 3. Současný stav Crewship

### 3.1 Co už existuje

- **Release profil je `CODEX_CLI`.** Kontrakt 2026-09-23 změnil kandidáta na `CODEX_CLI` s OpenAI. Claude pro 1.0 testovací provider není. Kandidát zůstává neověřený, dokud neprojde T06/T07[^k1].
- **E0 identita běhu.** Každý běh má vlastní HOME (`/crew/runs/<slug>/<runID>`) s `.claude.json`, `.mcp.json`, `.codex/`, skills a MCP OAuth soubory. Vlastní je i output, secrets, scratch, tmux session a args/env/FIFO soubory (`internal/orchestrator/run_paths.go:16-37`, `orchestrator_exec_env.go:98,335`, `orchestrator_run.go:2181`). `run_id` se validuje regexem `^[A-Za-z0-9_-]{1,80}$` (`run_identity.go:43`). `[a-z0-9_]` platí jen pro generátory. Úklid běhu je jedno `rm` adresáře runu (`run_paths.go:44-49`).
- **CLI bez resume.** Codex se spouští s `codex exec --json --skip-git-repo-check` (`adapter_codex.go:53`), **bez `--ephemeral`**. Claude s `--print --dangerously-skip-permissions --no-session-persistence` (`adapter_claude.go:109-116`). Persistenci session vypíná jen adaptér Claude. Codex bez `--ephemeral` zapisuje lokální rollout JSONL do `CODEX_HOME` (ověřeno v druhém kole oponentury s codex-cli 0.175.0: bez `--ephemeral` vznikl jeden rollout, s ním žádný), tedy do `.codex/` HOME běhu. Ten patří do testů úklidu a výmazu (T-F17). Nic nevolá `--resume` ani `--fork-session`. Kontinuitu drží Crewship.
- **Transkript.** Pravdou jsou soubory JSONL, SQLite je jen prohledávatelné zrcadlo (`conversation/store.go:237-240`). Transkript obsahuje supersede řádky, které zpětně skrývají dřívější tahy (rerun). Restore soubor přepisuje (`transcript_index.go:12-17`). CLI dostává historii jen jako rozpočtem omezené a kompaktované vykreslení (`orchestrator_run.go:1637-1646`).
- **Trvalý admission ledger** `internal/work/claim.go`. Má limity na server (8, z toho 2 rezervované pro chat), na agenta a na třídu. Vynucuje **jeden aktivní tah na session** (invariant I3 v `admitsTx`). Claim běží v jedné transakci s generací a vlastníkem.
- **Recovery ledgeru.** `RecoverExpiredLeases` vrací do fronty jen pokusy ve stavu `planned`. Pokus ve stavu `starting` nebo `confirmed` jde do `needs_reconciliation` a drží si kapacitu, dokud někdo neověří locator (`work/transition.go:366-382`). Cestou ven je administrátorský `Resolve` (`transition.go:694-727`). Expirovaný lease se tedy automaticky **nepřebírá**.
- **Chat přes ledger.** Tahy chatu jdou přes `BeginHostChat` s kontrolou generace (`ErrStaleGeneration`, `work/host_chat.go:57-130`). Přijetí je ale svázané s okamžitým získáním slotu: bez volné kapacity vrátí `work.ErrNoWork` a API odpoví `429 chat execution capacity unavailable` (`api/host_chat_work.go:51-54`). Ledger už třídu `chat` má (`work/work.go:257`).
- **Ledger a dispatcher pro background.** Nativní webhooky agenta (`webhook`, `agent_run`), plánované běhy agenta (`schedule`, `agent_run`) a assignments už běží přes společný dispatcher se `SerialAgentLimits()` (`api/webhook_dispatcher_wiring.go:111-120`). Migrace je tedy částečná: běh rutiny z webhooku (`pipeline_run`) řídí pipeline API, ne společný dispatcher (`api/work_items.go:482-484`). Chat, přímé běhy a pipelines mají vlastní cesty.
- **Trvalá fronta chatu B4** (`internal/chatqueue/store.go:1-41`). Zprávy v rámci **téhož chatu** se ukládají s autorem, limit `MaxQueuedPerChat = 20`, po restartu se fronta pozastaví.
- **Kontrakt mutace paměti** `internal/memory/mutate.go` a `mutate_ledger.go`. Flock na soubor, idempotency přes `operation_id`, kontrola driftu, CAS (`expected_revision` nebo SHA), deklarované removals přes `memdiff`, trvalý intent a recovery podle base a target hashe. Pořadí: commit trvalého intentu, pak fsync a atomický rename kanonického souboru, pak potvrzení revize v SQLite (hook `before_confirm`, `mutate.go:706-764`). Mezi renamem a potvrzením už čtenáři živého stromu vidí nový obsah. Recovery umí přejmenovaný intent dokončit podle target hashe. Žádná SQLite transakce nepřesahuje souborové I/O (`mutate.go:57-60`). Automatický merge není: agent při konfliktu znovu čte, nejvýš 2 pokusy (`mutate.go:101-108`). `OpReplace` vždy nahrazuje celé tělo (`mutate.go:83-93`). `memdiff` je Myersův diff s ověřením removals, 3-way merge ani pojem sekce nemá (`memory/memdiff/doc.go`).
- **Hostitelský endpoint mutace paměti** `POST /api/v1/internal/memory/mutation` (`api/memory_mutation.go:1-48`, `router_internal.go:209-222`). Ověřuje per-run bearer capability a aktuální generaci běhu v ledgeru. Sidecar na něj zápisy přeposílá a do legacy režimu přejde jen tehdy, když request prokazatelně nebyl odeslán (`sidecar/memory_write.go:345-380`). Kontrola generace (`authorizeRun`) je samostatný dotaz pod zámkem souboru, ne součást jedné transakce s potvrzením (`memory_mutation.go:750-824`, volání `mutate.go:579`).
- **Append s člověkem ve smyčce.** `POST /api/v1/agents/{id}/memory/entries` (`api/memory_user_entry.go`) a chat v5 „Remember from this chat“ (`propose_memory`, `chat_memory_saves.go`) s přesným undo.
- **Credentials.** Jedna deklarační tabulka (`auth_delivery.go:67-110`). Refresh token Codexu zůstává na serveru (`codexauth.go`, placeholder `rt.crewship-managed-no-refresh`). `DeliverProviderLogin` rozešle obnovený login do všech živých HOME agenta (`codex_auth_file.go:19-39`).
- **Skills a MCP** se renderují z DB pro každý běh (`skills_writer.go`, `exec_mcp_build.go`).
- **Prompt** je rozdělený na cachovaný prefix a volatile kontext (historie, recall, nudge, náklady). Blok paměti ale leží v cachovaném prefixu (`orchestrator_run.go:1640-1760`, `buildMemoryContext`).
- **Fan-out už existuje třikrát:** delegace (assign a mention s hloubkou a fan-outem ze serverových tabulek, `api/delegation_limits.go:1-55`), mission a issue engine (Lead po delegaci ukončí tah s výsledkem `WORK_CREATED`, engine sleduje workery a naplánuje revizi, rodič nedrží slot, `orchestrator_run.go:1678`) a `/spawn` s `/query`.
- **SQLite.** Celý pool používá `_txlock=immediate` a `busy_timeout` 30 s (`database/database.go:240-248`), `SetMaxOpenConns(5)` (`:270`). ADR naměřil, že zrušení kontextu čekání na zámek nepřeruší (500ms kontext vrátil po 5044 ms)[^k3]. Harness `tools/spike-river` se stejným DSN existuje.

### 3.2 Co paralelismus blokuje

| Blokátor | Kde | Dopad |
|---|---|---|
| **Druhý chat téhož agenta dostane `agent_busy`, ne frontu.** První chat běží, ostatní narazí na `AgentRunLock.TryStart`. Chování se liší podle druhu zprávy. **Soukromý chat:** `keepNotRun` zprávu uloží jako „not run“ s důvodem. Sama se nespustí, uživatel ji pošle znovu ručně přes „Send again“ a nová zpráva nevznikne. **Skupinový chat**, odložený resume a záměry Ask, Page a dokumentů: odmítnutí nic neuloží a klient vrátí zprávu do editoru (`keepable := info.Visibility != "group" && …`). **Síťové pokračování** zůstane ve frontě a spustí ho wake sweep. Do fronty B4 jde jinak jen `queue_if_busy` v rámci téhož chatu. | `chatbridge/bridge.go:1004-1035`, `:1406-1419`, `:1373-1390`, `chat_queue.go:188-190` | 5 lidí v 5 chatech dnes nečeká v řadě. Čtyři z nich dostanou odmítnutí a musí poslat znovu, ve skupině se jejich zpráva neuloží. Kontrakt přitom říká, že nová session „nedostane druhý chat slot; čeká“[^k1]. Neztrácí se potvrzený vstup, ale vstup se nepřijme, takže INV-1 se formálně neporušuje. Porušuje se požadavek kontraktu na čekání. |
| Přijetí chatu je svázané s okamžitým slotem | `api/host_chat_work.go:51-54` | Bez volného slotu `429`. Trvalé přijetí a získání slotu nejsou oddělené. |
| Profil 1+1 není zapnutý, `SerialAgentLimits()` všude | `work/claim.go:50-56`, `api/webhook_dispatcher_wiring.go:120`, `orchestrator/agent_admission.go:13-38` | Čeká na reálné T06/T07 na Codexu. Doklad o jejich úspěchu jsme nenašli. |
| Producenti práce ještě nejdou všichni přes ledger | #2643, kontrakt[^k1] | Nativní webhooky agenta, plánované běhy agenta a assignments už jdou přes dispatcher (§3.1). Chat, přímé běhy, query a pipelines včetně rutin z webhooku mají vlastní cesty. |
| Výchozí profil paměti není garantovaný | `sidecar/memory_write.go`, `CREWSHIP_MEMORY_REQUIRE_GUARANTEED` | Při selhání host bridge zůstává legacy cesta. |
| Zapisovatelé mimo `Mutate`: konsolidátor, `learned-*.md`, pins, peer cards, user model | `consolidate/approve.go:495-505`, `peer_card_writer.go`, `user_model_writer.go` | Konsolidátor bere FileLock, ale revizi v ledgeru neposune. Výsledkem je drift a `memory_conflict` u dalšího `Mutate`. |
| CLI smí editovat `~/.memory` přímo, prompt to radí | `run_paths.go:136-151` (symlink), `orchestrator/memory.go:424` | Obchází CAS. Drift skončí jako `memory_conflict` (`mutate.go:648`). |
| Revize je na soubor | `mutate_ledger.go` | Změna `AGENT.md` a `lessons.md` není atomická. |
| `/workspace` je sdílený | `exec.go:68` („Other runs can see files left here“) | Souběžný git narazí na `index.lock`, `cannot lock ref`, checkout a větve. |
| Agenti sdílejí jeden kontejner crew | `orchestrator/exec.go` | N souběžných CLI dělí CPU a RAM kontejneru. N omezuje kontejner, ne orchestrátor. |
| MCP OAuth tokeny v každém HOME zvlášť bez fan-out (**neověřeno**) | `mcp_*_inject.go` | Refresh probíhá v každé kopii zvlášť. |
| Stejné UID, sidecar a localhost. Spike E1 nebyl proveden. | rozhodovací PRD §4, `SPIKE-RUN-ISOLATION-E1.md` (odstraněn v `7615247cd`) | Kopie si navzájem plně důvěřují. Nejde o bezpečnostní izolaci. |
| Fork group, parent a join barrier neexistují jako samostatné pojmy | — | Pro 1.1. Join issue enginu je jen vzor, obecný join chybí (§6.3). |

### 3.3 Co z toho plyne

Pro 1.0 chybí hlavně fronta napříč chaty s trvalým přijetím odděleným od slotu, dokončení migrace producentů na ledger a garantovaný profil paměti. Fork v 1.1 bude N běhů s různými `run_id`, stejnou `config_version`, snímkem vyřešené historie a čtením aktuální paměti. Pro něj chybí vlastní životní cyklus (identita, bariéra, nový běh rodiče), izolace workspace, sjednocené limity s delegací a protokol slučování paměti.

---

## 4. Jak to řeší konkurence

| Systém | Mechanismus | Co dělá dobře | Co dělá špatně |
|---|---|---|---|
| **Claude Code / Agent SDK: resume a fork session**[^1] | JSONL transkript. Fork dá nové session id s kopií historie, originál se nemění. Fork „branches the conversation history, not the filesystem“. | Čisté oddělení identity a forku. Docs radí držet výsledky jako stav aplikace. | Fork živé session čte poslední flushnutý JSONL[^2]. Session id v system promptu ruší prompt cache: 35 513 read a 18 660 creation u forku proti 53 652 a 377 u resume[^3]. Hlášení uživatele bez logů: druhý proces běžel 11 h vedle původního, pushnul větev a otevřel MR, původní připravil stejný push[^4][^5]. |
| **Claude Code subagenti**[^6] | Fresh subagent (jen brief) nebo fork subagent (celá historie, sdílí prompt cache rodiče, „costs less than a fresh subagent“). Vrací jen finální výsledek. Volitelně `isolation: worktree`. Fork nesmí dál forkovat. | Dva jasné režimy. Fork záměrně dědí plnou historii kvůli cache. Worktree na spawn. | Paměť jsou soubory bez merge protokolu. `MEMORY.md` se přepsal na jeden řádek a 138 souborů osiřelo[^7]. Sdílený git index smazal cizí pushnutou práci[^8]. Issue k race na `MEMORY.md` zavřel bot pro neaktivitu, bez reakce maintainera, a zamkl ho[^61]. |
| **Claude Code agent teams**[^9] | Lead plus teammates bez historie leadu. Úkoly mají file lock, schránky jsou JSON soubory. | Explicitní claim lock, upřímná dokumentace („two teammates editing the same file leads to overwrites“). | Bez resume, stav úkolů se opožďuje, náklady rostou lineárně, jen jeden tým na session. |
| **OpenAI Codex: `spawn_agent`**[^10][^83][^11] | V1 má `fork_context: bool`, výchozí false, tedy bez forku. V2 má `fork_turns`, výchozí `all`. Číselné hodnoty se ve V2 přijímají jen kvůli kompatibilitě a dají celou historii. Limit hloubky a souběžných vláken. Desktop má jednoho zapisovatele na vlákno (Retry / Branch chat). | Pevný limit hloubky. Exkluzivní vlastník vlákna místo dvou zapisovatelů. | Jedna dlouhá session plná obrázků (n = 1): 6 z 6 workerů s plnou historií kompaktovalo do 45 s (329–342k vstupu). Mechanismus odvodil komentátor, ne maintainer[^12]. TS SDK tiše rozdělí souběžné běhy[^13]. Fork obsahoval pozdější historii[^82]. Zámek bez vlastníka a bez expirace[^77]. |
| **OpenAI Codex Memories**[^15] | Fáze 1: extrakce z každého vlákna s leasem. Fáze 2: jeden globální lock, jeden konsolidační subagent, git baseline. Fáze 2 načte **omezenou sadu top-N** vstupů fáze 1 a přepíše `raw_memories.md`. | Nejbližší analog „jedné pravdy“: mnoho vstupů, jeden kurátor s leasem, diff proti baseline a rollback. | Výběr top-N je sám ztrátový: vstupy mimo něj se do konsolidace nedostanou. Stránkování přes LIMIT/OFFSET mimo transakci přeskakuje nebo zdvojuje[^16]. |
| **OpenAI Assistants / Responses / Conversations**[^40] | Jeden aktivní run na vlákno, chyba `conversation_locked`. Větvení přes `previous_response_id`. | Fail-fast, žádná tichá korupce. | Zámek visí, i když klient myslí, že skončil. Retry přenáší na klienta. |
| **OpenAI Responses WebSocket lanes**[^41] | `stream_id` je FIFO pruh, různé pruhy běží souběžně (16 in-flight, 32 pruhů). | FIFO v konverzaci, paralelismus mezi konverzacemi. | Se `store=false` závisí fork na volatilní cache. |
| **OpenAI Agents SDK sessions**[^17] | SQLite/Redis backendy. Branch od tahu. Kompakce se přeskočí, když historii změnil jiný běh. | Optimistická kontrola před kompakcí. | Žádná garance pro dva běhy na jednom `session_id`. |
| **LangGraph / LangSmith**[^18][^19] | Checkpoint na superstep. Reducer na kanál. Double texting: enqueue (výchozí), reject, interrupt, rollback. | Merge deklarovaný na pole. Explicitní politika vstupu s výchozím enqueue. | Race v `put_writes`[^20]. Schválený tool běží dvakrát[^21]. Vlákno se zablokuje po chybě[^22]. Dva workery na jednom vlákně tiše forknou historii s exit 0[^39]. |
| **Letta Conversations + shared blocks**[^24][^25] | Jeden agent, N konverzací. Paměťové bloky sdílené, změny vidí všichni hned. | Model, který vlastník popisuje. Insert bezpečný, replace jako CAS, rethink (přepis celého bloku) last-writer-wins. Bloky mají optimistické zamykání (`ConcurrentUpdateError`/409), chyba je vzácná (~11 ze 165k běhů; issue je označené jako spam a zamčené, doklad slabý)[^26]. | Endpoint `messages.create` není thread-safe. `memory_rethink` ztrácí zápisy. Otrávená sdílená paměť prosakuje mezi sessions[^27]. |
| **Letta MemFS (git)**[^28] | Paměť je git repo, subagenti ve worktree. | Historie, diff, rollback. | Konflikt zablokuje headless běh[^29]. Textový merge není sémantický[^68]. |
| **OpenHands SDK**[^30] | `Conversation.fork` jako deep copy událostí. | Event-sourced model. | Fork zahazoval confirmation policy a hooks[^31]. Lost update secrets[^32]. Spawn z prohlížeče se ztratí nebo zdvojí[^33]. |
| **Google ADK**[^34] | Scope stavu: session, `user:`, `app:`, `temp:`. Zápisy jako `state_delta`. Lock na session v DB. | Šablona scope pro chat, osobu a agenta. | Potvrzený tool běží dvakrát, oprava funguje jen v jednom procesu[^35]. |
| **AWS Bedrock AgentCore Memory**[^84][^85] | Krátkodobé události podle actor a session. Asynchronní extrakce a konsolidace do dlouhodobé paměti v namespace podle scope. | Přímý analog kurátora a scope osoby. Konsolidace mimo tah. | Chování při souběžné konsolidaci téhož namespace v rešerši nedohledáno (**neověřeno**). |
| **Mastra working memory**[^86] | Scope `resource` proti `thread`. Schema-based working memory s merge po polích. | Klíčovaná fakta místo volného textu. S `@mastra/pg` běží merge v řádkově zamčené transakci. | Ostatní adaptéry slučují v aplikaci, což serializuje zapisovatele jen v jednom procesu. Atomicita tedy závisí na úložišti. |
| **Cursor parallel agents**[^87] | Až 8 agentů, každý ve vlastním git worktree. | Produkční vzor pro izolaci souborů. | Sloučení výsledků je na uživateli. Selhání z issue trackeru nedohledána (**neověřeno**). |
| **Claude Tag (Slack)**[^42][^43] | Vlákno = session s vlastním sandboxem. Kanál má paměťové poznámky. Kdokoli v kanálu může steerovat běžící session, zpráva se zapracuje do probíhající práce. Zprávy nesou atribuci. Config se zamkne na začátku vlákna. | Produkční vzor „jeden agent, hodně lidí“: paralelismus po vláknech, přístup daný kanálem, atribuce. | V self-hosted prostředí se sdílenými kontejnery zůstávají transkripty a paměť po sessions[^43]. Konflikty zápisů do poznámek kanálu nejsou popsané. |
| **Cloudflare Durable Objects + Agents SDK**[^44][^45] | Actor na instanci. `messageConcurrency`: queue, latest, merge, drop, debounce 750 ms. | Bohatý výběr politik. Nepotvrzuje neuložený stav. | „Single-threaded“ se prolíná v každém await. Jeden actor na agenta omezuje propustnost. |
| **Restate Virtual Objects**[^46] | Klíč má exkluzivní handler pro zápis, sdílené handlery jen čtou. | Zápis exkluzivně, čtení neblokuje. | Deadlock při request-response mezi exkluzivními handlery citovaná stránka nezmiňuje (**neověřeno**). |
| **Actor frameworky: Orleans, Dapr, Akka**[^88][^89][^90] | Turn-based konkurence na actor, volitelná reentrance. | Zralý vzor jednoho zapisovatele na klíč. Reentrance je opt-in. | Podrobnosti v této rešerši neověřeny z primárního zdroje (**neověřeno**). |
| **Temporal entity workflow**[^47] | Workflow ID = entita. Signály, updates, Continue-As-New. | Silná sémantika jednoho zapisovatele. | Těžká infrastruktura (pro 1.0 vyloučená). Vzor nedoporučuje nad ~100 aktualizací/s na entitu. |
| **Microsoft Agent Framework**[^48] | Agent bezstavový, stav nese `AgentSession`. | ID session není autorizační hranice, výslovně. | Cachovaný klient CLI spojil dvě sessions a prosákl stav[^48]. |
| **Graphiti concurrent ingestion**[^50][^51] | Admit → Analyze (paralelně, vznikne ChangeSet) → Commit (v pořadí, re-read, opravit kolize, uložit změny před aplikací) → Enrich. | Drahé uvažování paralelně, deterministický commit sériově. Finální changeset uložený před aplikací, replay bez volání modelu. | Novinka (merge 2026-11-15). Oprava kolizí spoléhá na LLM. Na backendu bez transakcí specifikace připouští částečný zápis[^51]. |
| **Graphiti/Zep bitemporální graf**[^52] | `t_valid`/`t_invalid` plus čas transakce. | Auditovatelná „pravda k času T“. | Bulk nevidí rozpory v dávce[^53]. Souběh remove a add ztratil fakt v 19 z 20 běhů[^54]. LLM soudce 7/15 proti 14/15 podle schématu[^55]. |
| **Mem0**[^56][^57] | Původně ADD/UPDATE/DELETE/NOOP rozhodované LLM, dnes jen ADD. | Uznali, že DELETE rozhodovaný LLM není bezpečný. | TOCTOU duplicity[^56], rozpory[^57], lost update metadat[^58], chybí idempotency[^59]. |
| **Chroma Fission**[^60] | Pesimistické zámky stránek, wound-wait, „goodput“. | Přerušené uvažování je drahé, pojmenovaně. | Git prototyp: 7 z 8 volání to vzdalo. |
| **Devin managed Devins**[^36] | Koordinátor a děti ve vlastních VM s ACU limity. | Tvrdá izolace, rozpočet na dítě. | Co dítě dědí, nepopisuje (**neověřeno**). |
| **Manus Wide Research**[^37] | Map-reduce, sub-agenti s prázdným kontextem. | Žádné sdílení, žádný konflikt. | Jen tvrzení výrobce (**neověřeno**). |
| **Orca**[^38] | Worker v git worktree, koordinátor sbírá diffy a PR. | Izolace souborů. | Vlastní model paměti nemá. |

**Mezery rešerše.** GitHub Copilot coding agent a subagenti Gemini CLI nebyli zkoumáni. Jsou relevantní pro budoucí adaptéry.

**Shrnutí tabulky.** Fork transkriptu umějí všichni. Souběžné konverzace bezpečně řeší ti, kdo drží nejvýš jeden aktivní tah na konverzaci. Bezchybné sloučení paměti nemá nikdo. Nejblíž jsou Codex Memories (jeden kurátor, ale top-N a OFFSET), Graphiti (sekvenovaný commit, ale nový) a Mastra (klíčovaná fakta s atomickým merge, ale jen na PG).

---

## 5. Selhání a poučení

| # | Třída selhání | Doklady | Poučení pro Crewship |
|---|---|---|---|
| S1 | **Dva živí zapisovatelé jedné konverzace** | Claude Code resume bez zámku (hlášení uživatele)[^4][^5]. Stale worker v LangGraph s exit 0[^39]. Codex SDK tiše rozdělí vlákno[^13]. | Lease s generací, fencing zprostředkovaných commitů, revokace capability. Tiché prolínání nikdy. |
| S2 | **Lost update ve sdílené paměti** | `MEMORY.md` na jeden řádek[^7], race bez zámku[^61], `memory_rethink`[^25], Mem0[^58], OpenHands secrets[^32]. | Replace jen přes CAS. Odstranění bez deklarace se odmítne (`ErrUndeclaredRemoval` existuje). |
| S3 | **Duplicity a TOCTOU** | Mem0[^56]. Codex OFFSET[^16]. Codex top-N[^15]. | Kurátor (1.1) čte všechny operace do watermarku, ne top-N, a nikdy přes OFFSET. Dedup v commit fázi. |
| S4 | **Rozpory, které nikdo nezachytí** | Graphiti bulk[^53], Mem0 ADD-only[^57], git merge EUR/USD[^68]. | Fakta zneplatňovat. Nejistý výsledek k revizi uživatelem. Měřit kvalitu (T-F19). |
| S5 | **Halucinace při sloučení** | LLM soudce 7/15[^55]. LLM DELETE mazal platná fakta (Mem0). Cognition: konfliktní implicitní rozhodnutí dětí[^66]. | LLM jen navrhuje. Mazání rozhodnuté LLM nikdy bez člověka. |
| S6 | **Drift kontextu mezi forky** | Fork živé session čte starý flush[^2]. Fork dostal pozdější historii[^82]. Fork neví, že je fork[^78]. | Fork jen na hranici tahu ze snímku vyřešeného pohledu. Brief výslovně říká „jsi fork X skupiny G“. |
| S7 | **Ztracená policy při forku** | OpenHands[^31]. | Fork přebírá policy a `config_version` z konstrukce. T-F16. |
| S8 | **Lineage a směrování** | Notifikace jde rootu[^78]. Úloha retargetuje fork[^79]. Spawn se ztratí nebo zdvojí[^33]. | Lineage v ledgeru, výsledky přes durable outbox. |
| S9 | **Side effect dvakrát** | ADK[^35], LangGraph[^21]. | Operation ID před voláním. `unknown` jde na reconciliaci. |
| S10 | **Kolize workspace** | Sdílený git index[^8]. Agent teams[^9]. | Worktree mimo úklid běhu, serializace aktualizací refů. T-F10. |
| S11 | **Kolize stavu vendor CLI** | SQLite store Claude Code zamrzl[^76]. Codex a sdílený SQLite na NFS[^80]. | Per-run HOME (už je). Nesdílet `~/.claude` ani `~/.codex`. |
| S12 | **Únik mezi uživateli a sessions** | Agent Framework[^48]. Letta[^27]. Požadavek na session scope[^81]. Claude Tag v self-hosted prostředí se sdílenými kontejnery[^43]. | Scope paměti po osobě. Autorizační model sdíleného chatu (§6.2). |
| S13 | **Exploze nákladů** | Multi-agent ~15× tokenů chatu, až 50 subagentů na jednoduchý dotaz[^67]. Ztráta prompt cache u forku[^3]. Plná historie ve forku kompaktuje (n = 1)[^12]. | Rozpočet na skupinu forku. Byte-identický prefix. Výchozí kontext forku rozhodnout měřením. |
| S14 | **Zámek bez vlastníka a expirace** | Codex[^77]. OpenAI[^40]. | Lease s expirací, viditelný vlastník, ruční uvolnění v UI. |
| S15 | **Souběh refreshe credentials** | Přímý doklad z konkurence chybí. Codex riziko Crewship odstranil designově. MCP OAuth (**neověřeno**). | Ověřit MCP OAuth, případně fan-out. |
| S16 | **Ztráta práce při restartu v procesní frontě** | LangMem (**neověřeno**)[^49]. Cloudflare fire-and-forget[^44]. | Fronta a kurátor v SQLite, ne v paměti procesu. |
| S17 | **Odmítnutí místo fronty** | Crewship dnes: `agent_busy` u druhého chatu (`bridge.go:1406-1419`). OpenAI `conversation_locked`[^40]. | Trvalá fronta napříč chaty agenta s férovostí (1.0). |
| S18 | **Souběh nástrojů zahltí CPU** | U SWE-Agenta tvoří Bash a Python 43,8–78,7 % latence[^69]. | N souběžných instancí v jednom kontejneru crew narazí na CPU. Měřit před volbou N. |
| S19 | **Nezrušitelné čekání na zámek SQLite** | ADR: 500ms kontext vrátil po 5044 ms[^k3]. | Skutečným selháním je vyčerpání poolu 5 spojení, ne `SQLITE_BUSY`. Krátké transakce, ReadOnly čtení. |

**Anomálie podle formální práce[^64].** Preprint jednoho nezávislého autora. Hodnoty stale generation 1 %, 35 % a 100 % jsou výsledky citlivostní analýzy na záměrně sestavených zátěžích, ne četnost v praxi. SSI na commitu stojí ~0–8 %, pesimistické zamykání až 1,6–2,3× tokenů. Bereme jen směr: optimistický snímek s kontrolou při commitu je levnější než zámky přes inference.

---

## 6. Zlatý standard

Syntéza: konverzace jako jednotka serializace (OpenAI, LangGraph, Claude Tag, Restate, actor frameworky), mnoho zapisovatelů a jeden kurátor (Codex Memories, AgentCore, Letta), sekvenovaný commit s uloženým changesetem (Graphiti), klíčovaná fakta (Mastra) a stávající kontrakt `Mutate`. U každé části je uvedeno, co patří do 1.0 a co do 1.1.

### 6.1 (a) Model identity

```
Agent          = šablona (config_version: prompt, skills, MCP, policy, tool allowlist, credentials ref)
               + sdílené znalosti (kanonická paměť po scope: agent, crew, osoba)
Konverzace     = vlastní historie (JSONL = pravda, SQLite = zrcadlo), vlastní checkpoint, jeden aktivní tah
Run (instance) = efemérní pokus: run_id, generation, config_version, memory_read_revision, HOME, workdir
Fork (1.1)     = vlastní životní cyklus v ledgeru: parent_run_id, fork_key, fork_point
                 (conversation_id, hranice tahu), snímek vyřešeného pohledu, brief
```

| Složka | Instance (jiný chat) | Fork (dítě, 1.1) | Duplikát (větev konverzace, 1.1) |
|---|---|---|---|
| Config, skills, MCP, policy | `config_version` zmražená při startu | stejná verze jako rodič, povinně | aktuální verze při vytvoření |
| Credentials | odkaz, render pro každý run | odkaz, render pro každý run | odkaz |
| Historie | vlastní konverzace | snímek vyřešeného pohledu na hranici tahu, kontext podle `fork_context` | kopie vyřešeného pohledu, pak samostatná |
| Paměť | čtení aktuálního stavu, zápis přes `Mutate` | totéž | totéž |
| Workspace | dnešní sdílený strom | vlastní worktree nebo klon (§6.5) | jako instance |
| Výstup | do své konverzace | jeden strukturovaný výsledek rodiči | do své konverzace |

**Copy-on-write?** Historie potřebuje **snímek**, ne odkaz. Transkript není neměnný: supersede řádky zpětně skrývají tahy a restore soubor přepisuje (`transcript_index.go:12-17`). Fork proto zaznamená viditelné řádky a stav supersede k bodu forku. Paměť se pro zápis nekopíruje, jinak vznikne N pravd. Workspace ano, přes worktree nebo klon, protože E0 nemá overlay ani CoW FS.

**Fork jen na hranici tahu.** Crewship rozpracovaný trace nástrojů rodiče neukládá ani nečte. Claude běží s `--no-session-persistence`, lokální záznam Codexu (bez `--ephemeral`) Crewship nepoužívá. Fork z běžícího rodiče by viděl jen poslední uložené zprávy, tedy selhání S6. Fork uvnitř tahu je povolený jen s explicitním briefem a dokumentuje se, že trace nástrojů se nepřenáší.

**CLI resume.** Pro 1.0 ani 1.1 **nezavádíme CLI `--resume` ani `--fork-session`**. Vazba je `conversation_id` v Crewshipu.

### 6.2 (b) Chat s pěti lidmi

**Případ 1: 5 lidí, každý ve svém chatu s agentem.**

- **1.0:** trvalá fronta napříč konverzacemi agenta, **uvnitř existujícího kontraktu**. Funguje už v sériovém režimu (agent celkem ≤1). Pravidla návrhu:
  - **Trvalé přijetí je oddělené od získání slotu.** Server zprávu zapíše do mailboxu se `seq`, autorem a `client_message_id` (unikátní na workspace, uživatele a session, kontrakt §7[^k1]) a teprve pak potvrdí. Slot se získá později. Dnešní `429` z `BeginHostChat` (§3.1) zůstane jen pro stav, kdy je plná i fronta.
  - **Jediný vlastník spuštění.** Frontu vybírá jeden dispatcher přes ledger. Žádné druhé spouštění z `chatbridge` vedle něj.
  - **Třída `chat` v ledgeru**, která už existuje (`work/work.go:257`). Žádná nová třída.
  - **UI z B4.** Znovu použít části fronty B4 (pozice, pauza po restartu, zrušení položky).
  - **Pořadí podle kontraktu §6:** round-robin mezi workspace a agenty, uvnitř FIFO podle `eligible_at` a přijetí, aging po 60 s[^k1]. Round-robin mezi **uživateli** uvnitř jednoho agenta kontrakt neurčuje. Je to samostatné produktové rozhodnutí (§9).
  - **Plná fronta** vrátí výslovné nepřijetí. Klient zachová rozepsanou zprávu a netvrdí, že je uložená (kontrakt §6).
- **1.1:** N chat slotů na agenta za příznakem, až po měření CPU a RAM kontejneru a limitů předplatného (§6.6). Ve variantě B (§1) by se přesunulo do 1.0.

**Případ 2: 5 lidí v jednom sdíleném chatu.** V jednom transkriptu nejvýš jeden aktivní tah. Každá zpráva dostane trvalý záznam se `seq` a autorem.

| Politika | Chování | 1.0 |
|---|---|---|
| `queue` | FIFO, každý tah zná autora zprávy | **ano, výchozí** |
| `merge` | Dávka zpráv jednoho autora v debounce okně se spojí do jednoho tahu | ne, 1.1 (okno určit měřením) |
| `steer` | Zpráva do běžícího tahu | Ne. Kontrakt říká, že další zpráva v 1.0 „nepřerušuje tah a nevstupuje do něj jako steering“[^k1]. Dnešní `Steer` s tím nekoliduje: každý steer jen zařadí zprávu pro další tah a tah nespouští (`steer.go:89-95`, `:120-129`). Další vstup uživatele v release profilu jde stejným mailboxem jako ostatní zprávy. |
| `interrupt` | Zastavit tah, zachovat částečný výsledek | později, za příznakem |
| `reject` | `409 agent_busy`, jen pro API klienty | volitelné |
| `rollback` | **nezavádět**, ničí vstup jiného člověka[^19] | ne |

**Autorizační model sdíleného chatu.** Bez něj je případ 2 nebezpečný (confused deputy: uživatel bez práva přiměje agenta použít credentials crew).

| Otázka | Návrh |
|---|---|
| Pod čí identitou tah jedná | Pod identitou agenta a crew. Tah nese `on_behalf_of` = autor zprávy, která tah spustila. |
| Kdo smí do chatu psát | Jen účastníci s právem na chat a crew. Přístup je daný chatem, jako kanál v Claude Tag[^42]. |
| Kde se oprávnění ověřuje | **Při vyzvednutí z fronty** (oprávnění se mohlo mezi potvrzením a spuštěním odebrat) a **u každé zprostředkované akce**, i u akcí bez schvalovacího dialogu (MCP, host endpointy, credentials crew). Kontrola jen v approval dialogu nestačí. |
| Kdo schvaluje tool call (approval mode) | Autor zprávy, která tah spustila, a jen pokud má právo na danou akci. Jiný účastník schválit nesmí. |
| Kdo smí stop | Autor tahu a vlastník crew. |
| Kdo smí měnit zadání (steer, 1.1) | Jen autor tahu. Ostatní jdou do fronty. |
| Osobní paměť ve sdíleném chatu | Do promptu jde jen `peers/{autor}.md` autora aktuálního tahu. Peers scope jiných účastníků ne. Riziko zůstává: odpověď vidí celá skupina, takže osobní paměť autora může prosáknout do skupinově viditelné odpovědi. Návrh: ve skupinovém chatu osobní paměť jen se souhlasem autora, nebo vůbec. |
| Audit | Každá akce agenta nese autora a `on_behalf_of`. |

Test T-F18 ověří pokus o eskalaci přes sdílený chat, únik osobní paměti do skupinové odpovědi a odebrání oprávnění po potvrzení zprávy, ale před jejím spuštěním.

**Paměť a soukromí.** Co se agent dozví od osoby X, jde do scope osoby (`peers/{user}.md`, ADK `user:`[^34], AgentCore actor namespace[^85]). Do scope agenta nebo crew to postoupí jen člověk (1.0) nebo kurátor se schválením (1.1).

### 6.3 (c) Routines a fork (1.1)

**Rozhodnutí (revize 3): fork má vlastní životní cyklus, ne „assignment na sebe“.** Revize 2 navrhovala fork jako assignment cílený na stejného agenta s joinem přes `WORK_CREATED`. Obojí v kódu neplatí:

- assignment na sebe sama API dnes odmítá: „cannot assign work to yourself“ (`api/assignments_run.go:342-345`),
- `WORK_CREATED` je jen hodnota výsledku assignmentu (`orchestrator/outcome.go:34`). Trvalý join nad ní dělá jen issue engine: po delegaci naplánuje revizi Leadem (`orchestrator_run.go:1678`, `mission_tasks_planning.go:251`). Obecná join bariéra pro libovolného rodiče to není.

Fork proto potřebuje vlastní životní cyklus v ledgeru:

1. **Trvalá identita rodiče a dětí:** `parent_run_id`, `fork_key`, `fork_point`, idempotentní spawn (§6.7).
2. **Uvolnění slotu:** rodič po spawnu ukončí tah a slot uvolní. Pravidlo kontraktu, že koordinátor čekající na dítě nedrží execution slot[^k1].
3. **Doručení výsledku:** výsledek dítěte jde do durable outboxu ve stejné transakci jako přechod do `done`.
4. **Nový běh rodiče:** po splnění bariéry (`all`, `first_k`, `deadline`) vznikne nová práce rodiče v ledgeru s výsledky dětí jako vstupem.

Ze stávajícího převezme stropy fan-outu a hloubky ze serverových tabulek (`delegation_limits.go`). Fork se do nich **počítá**, nesčítá se zvlášť, jinak hrozí obejití stropů. Dál platí hloubka 1 (dítě nesmí forkovat), snímek vyřešené historie a izolace workspace. Vzorem pro bariéru je issue engine, ne jeho kód.

**`fork_context`: výchozí hodnota zůstává otevřená do měření.** Doklady si odporují:

- Pro plnou historii: Cognition radí „share full agent traces, not just individual messages“[^66]. Fork v Claude Code záměrně dědí celou historii, protože sdílí prompt cache rodiče a je levnější než fresh subagent[^6]. Brief tuto úsporu ruší (S13, [^3]).
- Pro brief: riziko konfliktních implicitních rozhodnutí (S5) a kompakce při plné historii. Doklad z Codex #64483 je ale jen jedna session plná obrázků[^12].

Návrh měření: porovnat `brief`, `summary` a `full` **na stejných úlohách** při byte-identickém prefixu. Metriky: kvalita výsledku, tokeny, poměr cache read/creation, četnost kompakce. Kandidát na výsledek je hybrid: plný prefix, dokud se vejde pod práh kontextu, jinak summary.

**Další pravidla forku:**

- Join: `all`, `first_k` nebo `deadline`. Dítě ve stavu `needs_reconciliation` se počítá jako `unknown`. Bariéra po deadline pokračuje s částečným výsledkem a seznamem `unknown`. Nikdy nečeká bez meze.
- Dítě vrací jeden strukturovaný výsledek (`status`, `summary`, `artifacts[]`, `cost`). Výsledek je označený jako data bez autority, jako u Claude Code[^6].
- Pravidlo překryvu běhů téže rutiny (skip, queue, allow) je potřeba doplnit. V rešerši ověřené není.

### 6.4 (d) Model paměti

**1.0: garantovaný profil, CAS a viditelný konflikt (v mezích rozhodovacího PRD).**

- `ProfileGuaranteed` je výchozí. Sidecar jde přes host endpoint s capability a generací. Legacy fallback **jen v režimu bez povinné garance** a jen tam, kde to dovoluje dnešní pravidlo (request prokazatelně neodeslán), a viditelně v logu. V režimu s povinnou garancí legacy fallback neexistuje.
- Bod publikace má **trvalý záznam** (revize, generace pokusu, platnost leasu v okamžiku publikace) pro paměť i kanonický JSONL transkript. Čtenáři (prompt, `memory.read`, FTS) i recovery po restartu se řídí jen tímto záznamem. Dnešní chování se zachová: když je garantovaný profil vyžadovaný a host zápis není dostupný, sidecar vrátí `503 memory_profile_unmet` a lokálně nic nezapíše (`sidecar/memory_write.go:481-487`).
- Všichni zapisovatelé přes `Mutate`: konsolidátor (`approve.go` musí posunout revizi v ledgeru), peer cards, user model, `learned-*.md`, pins.
- `append` s `operation_id` je souběžně bezpečný.
- `replace` přes CAS. Konflikt se ukáže uživateli v UI s diffem. Agent dnes znovu čte a zkusí to nejvýš dvakrát (`mutate.go:101-108`). To zůstává.
- Žádné automatické sémantické slučování (rozhodovací PRD §7). Op-log jako zdroj pravdy je podle rozhodovacího PRD §5 výzkum pro 1.1.
- Nudge v `orchestrator/memory.go:424` na přímou editaci `~/.memory` se odstraní.

**1.1: první kroky bez op-logu.** Op-log a kurátor zůstávají **výzkum**, jak říká rozhodovací PRD §5. Do 1.1 navrhujeme nejdřív:

- čtení **potvrzené revize** na hranici tahu (ne živého stromu),
- zpřístupnění vlastních nepotvrzených změn běhu (read-your-writes níže),
- klíčované operace pro adresovatelná fakta (`set_key`), kde LLM merge není potřeba.

**Výzkum pro 1.1+: op-log a kurátor (návrh změny ADR jen po výsledcích).** Změna PRD §5 a §7 přijde na řadu, až T-F06, T-F14 a T-F19 prokážou bezeztrátové sloučení. Bez nich garanci „sloučení bez ztráty“ nedáváme. Graphiti sice ukládá finální changeset před aplikací a replay nevolá model, jeho specifikace ale připouští částečný zápis na backendu bez transakcí[^51]. Codex Memories ve fázi 2 vybírá top-N[^15], Letta u přepisu celého bloku platí last-writer-wins[^25]. Žádný z nich bezeztrátovost nedokládá.

1. **Append-only log** `memory_ops` v SQLite se sekvencí a provenance.
2. **Kanonický kurátorovaný stav:** markdown zůstává kanonický (`AGENT.md`, `CREW.md`, `lessons.md`, `pins.md`, `peers/*.md`) s revizí v `memory_versions`.
3. **Odvozené indexy:** FTS5 a watcher.

| Operace (výzkum; `append` a `set_key` už v 1.1) | Kdo | Kdy se aplikuje | Konflikt |
|---|---|---|---|
| `append` s `operation_id` | kdokoli | hned přes `Mutate` | dedup podle `operation_id` |
| `replace_section` / `set_key` s `expected_revision` | kdokoli | hned, pokud revize sedí | **nová operace** adresovaná sekcí nebo klíčem. Dnešní `OpReplace` nahrazuje celé tělo. Při ztrátě CAS jde do `pending_merge`. |
| `replace` (celé tělo) | kdokoli | hned, pokud revize sedí | při ztrátě CAS dnešní `memory_conflict` s opakováním |
| `rewrite` / konsolidace / deduplikace | jen kurátor | sekvenovaný commit | CAS proti revizi, kterou kurátor četl |
| `invalidate` | kurátor nebo člověk | sekvenovaný commit | nastaví `valid_to` |
| `delete` | jen člověk | potvrzení v UI | — |

**Read-your-writes pro `pending_merge`.** Agent musí vědět, že jeho zápis ještě není kanonický. Výsledek operace vrátí `pending_merge` s `operation_id`. `memory.read` v témže běhu vrátí kanonický stav **a** seznam vlastních nepotvrzených operací. Jinak by agent vlastní zápis neviděl a změnil by se kontrakt, se kterým prompt počítá.

**Kurátor (výzkum, ne závazek 1.1):**

1. Jeden na scope paměti, exkluzivitu drží klíč scope v ledgeru s leasem a generací.
2. **Deterministický kurátor v Go běží jako job mimo sloty pro běhy** a nezabírá žádný z 8 slotů. **LLM kurátor** (sémantická fáze) běží jako běh se slotem třídy background a do rezervy pro chat se nepočítá.
3. Čte **všechny** operace `seq <= W`, ne top-N (S3), v **ohraničených dávkách** (strop počtu operací a bajtů na dávku). Čtení je `ReadOnly:true`, krátké a stránkované po watermarku. Dlouhá transakce by s `_txlock=immediate` brala zápisový zámek a držela WAL checkpoint (§6.7).
4. **Deterministická fáze:** append s neznámým ID aplikuje. U sekčních operací, které jen ztratily CAS, provede 3-way merge, pokud se změny dotýkají disjunktních sekcí. **3-way merge je nová práce**: `memdiff` ho dnes nemá. Potřebuje vlastní golden a property testy a čtení bázového obsahu z `memory_versions`.
5. **Sémantická fáze (volitelná):** jen pro deduplikaci a návrh řešení. **Sémantické konflikty rozhoduje člověk**, model jen navrhuje. Schéma začíná zdůvodněním[^55]. Výstup je changeset uložený před aplikací[^51]. Mazání jde vždy k revizi člověkem. Pod prahem kvality z T-F19 jen navrhuje.
6. **Commit** přes `Mutate` s fence generací kurátora. Watermark se posune spolu se záznamem o changesetu.
7. Replay po pádu použije uložený changeset a LLM nevolá (INV-4).

**Klíčovaná fakta.** Část paměti (preference, nastavení, kontakty) lze modelovat jako (entita, atribut, scope, platnost) s merge po polích, jako Mastra[^86]. Tam LLM merge není potřeba. Rozsah je otázka pro oponenturu.

**Co nepoužít:** CRDT zaručuje konvergenci, ne správnost[^63]. Version vectors nejsou potřeba, pořadí dá sekvence SQLite. Git merge jako engine sloučení neslouží (S4, [^29][^60]).

**Výmaz a retence (INV-9).** Platí pro 1.0 i 1.1:

- **Nejdřív dohledatelnost.** Než slíbíme výmaz, ověříme, že umíme dohledat všechny kopie údajů osoby X: kanonická paměť, `memory_versions`, transkripty, výstupy, výsledky forků, HOME runů včetně lokálních záznamů Codexu v `.codex/` (§3.1), FTS index a zálohy. Patří sem i obnova ze zálohy: po restore se smazané údaje nesmí vrátit.
- Žádost o výmaz osoby X zapíše tombstone. Obsah se odstraní ze všech dohledaných kopií.
- Pokud se op-log zavede (výzkum, viz výše), operace s osobními údaji se nahradí tombstonem nebo se použije crypto-shredding na klíč osoby. **Ani jedno samo nestačí**, když údaje leží ve sdíleném transkriptu nebo výstupu, který nese i jiné osoby a není šifrovaný jejich klíčem. Volba zůstává otevřená (§9).
- Odchod uživatele z peers scope spustí stejný proces pro `peers/{user}.md`.
- HOME runů a outputy forků mají retenci a mažou se při úklidu běhu.

**Přímé zápisy CLI do `~/.memory`.** Pod stejným UID je nelze vynutit. Návrh:

- 1.0: odstranit nudge. Drift detekuje `Mutate` a ukáže ho jako `memory_conflict`. **Detekce až při dalším `Mutate` ale nechrání čtenáře živého stromu.** Prompt builder čte živý strom (`orchestrator/memory.go:655-660`), takže jiný běh přímou editaci uvidí dřív, než ji kdokoli označí jako drift. T-F05 musí definovat, co čtenář v tomto okně vidí.
- 1.1 (paralelní profil): HOME dostane místo symlinku kopii snímku `.memory`. Rozdíl proti bázi se zachytává **průběžně** (watcher) a při reconciliaci, ne jen na konci běhu. Jinak se ztratí, když běh skončí v `needs_reconciliation` nebo HOME uklidí pád. Předpoklady: test kompatibility s reálnými nástroji CLI (zda snesou kopii místo symlinku) a jednotný pohled pro prompt i `memory.read`. Dnes prompt builder čte živý strom.

**Víc souborů najednou.** Dnes jeden intent na klíč. `changeset_id` jako skupina operací s kompenzací je možný krok, ale **není to atomická viditelnost přes víc souborů**: čtenář mezi dvěma soubory může vidět půlku změny. Plná atomicita zůstává otevřená.

### 6.5 (e) Izolace v kontejneru (E0)

| Oblast | Stav | Návrh |
|---|---|---|
| HOME, config CLI, `.codex`, `.claude.json`, `.mcp.json` | per run | beze změny |
| Login a secrets | per run, refresh token Codexu na serveru | beze změny. Refresh MCP OAuth při souběžných bězích není ověřený end-to-end (**neověřeno**). |
| tmux, args/FIFO/exit, output, scratch | per run | beze změny |
| `/workspace` (git), 1.1 | sdílený | Worktree nebo oddělený klon **mimo adresář runu**, s životností vázanou na fork skupinu až do joinu. Worktree sdílí refs, packed-refs, config a objekty, takže souběžné commity a fetch hlásí `cannot lock ref`. Návrh: aktualizace refů serializovat zámkem Crewship, nebo použít oddělené klony s `--reference`. Víc repozitářů v `/workspace`: worktree pro každý dotčený. Žádný repozitář: jen scratch. Automatický merge kódu nebude. |
| `/workspace` (mimo git) | sdílený | Fork jen čte. Platí dohodou, ne vynucením: CLI běží s `--dangerously-skip-permissions`. |
| `.memory` | symlink na živý strom | §6.4 |
| Prompt cache | Prefix a volatile část jsou oddělené. **Blok paměti je v cachovaném prefixu**, takže každý commit paměti zneplatní prefix u všech instancí. | Verzi paměti přesunout do volatile části, nebo přijmout zneplatnění a podle toho volit kadenci kurátora. Zda se do prefixu dostávají `run_id` nebo cesty E0, je **neověřeno**. T-F15. |
| CPU a RAM | sdílený kontejner crew | N souběžných CLI dělí kontejner. Měřit (S18). |
| UID, sidecar, localhost | sdílené | Žádná bezpečnostní izolace. Uvést v UI i v dokumentaci. |

### 6.6 (f) Admission, limity, férovost a rozpočty

- **Jediný zdroj pravdy je ledger** `work/claim.go`. `AgentRunLock` a `activeRuns` z něj odvozují stav nebo zaniknou (#2643).
- **1.0 profil:** 1+1 na `CODEX_CLI` po T06/T07. Chat ≤1, background ≤1 na agenta, 8 na server, 2 rezervované pro chat[^k1].
- **1.1 třídy:** `chat`, `background`, `fork_child`. `countLiveTx` a `admissibleClasses` dnes počítají jen chat a background (`claim.go:236-270`). `fork_child` se musí započítat do background pro rezervu chatu. Deterministický kurátor slot nezabírá (§6.4).
- **N>2 (1.1):** hodnota zůstává otevřená do měření. Vstupy: výsledek T-F13 (zápisy SQLite), kapacita CPU a RAM kontejneru při N souběžných instancích s reálnými nástroji[^69] a limity providera.
- **Skupina forků (1.1):** rozpočet tokenů, nákladů a deadline se rezervuje atomicky z rozpočtu crew (INV-7). Rodič na bariéře slot uvolní.
- **Férovost:** podle kontraktu §6 round-robin mezi workspace a agenty, uvnitř FIFO, aging po 60 s[^k1]. Round-robin mezi uživateli uvnitř agenta je samostatné produktové rozhodnutí (§9).
- **Provider a podmínky předplatného.** N kopií sdílí jedno předplatné. 429 se ošetří backoffem. Spotřebitelské podmínky OpenAI pro EU zakazují sdílet přihlašovací údaje a zpřístupnit účet komukoli jinému („You may not share your account credentials or make your account available to anyone else“)[^91]. Zda se to týká modelu Crewship (server používá login vlastníka a odpovídá dalším lidem), ze samotných podmínek určit nelze. Spotřebitelské podmínky Anthropic (§2) rovněž zakazují sdílet přihlašovací údaje či API klíč a zpřístupnit účet jiným osobám[^92]. Ani zde z textu samotného neplyne dopad na zprostředkování přes Crewship. **Profil pro víc uživatelů proto plánujeme nad ověřeným API nebo organizačním přístupem**, ne nad spotřebitelským loginem. Limit souběžných sessions zůstává **neověřený**, nutné měření.
- **Adaptéry:** `CODEX_CLI` jako release kandidát. Claude a další adaptéry později, po vlastních T06/T07. Pro Codex ověřit: stav v `~/.codex` pro každý běh, souběh `codex exec` a chování placeholderu refresh tokenu při souběžných bězích.

### 6.7 (g) Selhání, recovery a „skoro exactly-once“

- **Fencing (INV-6): jediný bod publikace.** Platí pro commity, které Crewship zprostředkuje. Podmíněné potvrzení v SQLite nestačí: `Mutate` publikuje soubor atomickým renamem **před** potvrzením revize (`mutate.go:737-764`) a čtenáři živého stromu ho vidí hned. Kontrola přes `authorizeRun` proběhne ještě dřív (`mutate.go:579`) a ověřuje generaci a živý stav pokusu, ne expiraci leasu (`memory_mutation.go:773-824`). Návrh:
  - Každý zprostředkovaný zápis má **jeden bod publikace**. Tam se ověří autorita pokusu: generace **a platnost leasu**. Až za tímto bodem je změna viditelná.
  - **Čtenáři** (prompt builder, `memory.read`, FTS) čtou jen publikovaný stav, tedy potvrzenou revizi, ne živý strom.
  - **Recovery** dokončí intent jen tehdy, když autorita platila v bodě publikace. Intent pokusu, který autoritu ztratil, nedokončí ani podle target hashe.
  - Totéž platí pro **kanonický transkript JSONL** (§3.1): jeden bod publikace s kontrolou autority, čtenáři a restore ho respektují.
  - Přesun pravdy transkriptu do SQLite je alternativa pro 1.1, ne pro 1.0.
- **Po ztrátě leasu:** odvolá se bearer capability běhu (sidecar, host endpointy, MCP), runtime se tvrdě ukončí (kill tmux session). Shell uvnitř kontejneru Crewship nezastaví dřív, než proces zabije. Ledger to přiznává: „Fencing in the database does not stop an arbitrary shell inside a shared container“ (`transition.go:378-379`).
- **Restart.** Pokusy `planned` se vrátí do fronty. Pokusy `starting` a `confirmed` jdou do `needs_reconciliation` a drží kapacitu. Pro 1.0 je potřeba automatická reconciliace: ověřit locator, pak runtime adoptovat, nebo zabít a zneplatnit capability. Bez ní by sloty po restartu zůstaly obsazené až do ručního `Resolve`. Pro 1.1 bariéra počítá dítě v `needs_reconciliation` jako `unknown` po deadline (§6.3).
- **Spawn (1.1):** idempotency klíč `(parent_run_id, fork_key)`. Identita rodiče a dětí je trvalá v ledgeru (§6.3).
- **Výsledek dítěte (1.1):** řádek v durable outboxu ve stejné transakci jako přechod do `done`.
- **Cancel:** rodič zruší všechny děti. Zrušení dítěte nezastaví sourozence ani rodiče (rozhodovací PRD §7 test 3).
- **Externí efekty:** operation ID před voláním, výsledek `done`, `failed` nebo `unknown`.
- **SQLite.** Celý pool má `_txlock=immediate`, takže každá zapisovací i nečtecí `BeginTx` bere zápisový zámek. `busy_timeout` je 30 s a zrušení kontextu čekání nepřeruší[^k3]. Skutečné selhání je nezrušitelné zaseknutí a vyčerpání poolu 5 spojení, ne `SQLITE_BUSY`. Pravidla: žádná transakce přes LLM, tool call ani souborové I/O. Čtení kurátora a dashboardů `ReadOnly:true`, krátce a stránkovaně. Odhad zátěže musí zahrnout fencing kontroly a heartbeaty na každý zápis.

### 6.8 (h) Observabilita a UX

- **1.0:** chat ukazuje pozici ve frontě agenta („agent odpovídá jinému chatu, jste na řadě jako 3.“), autora každé zprávy a kdo drží lease, s možností ho uvolnit (S14). Panel paměti ukazuje konflikty `memory_conflict` s diffem a provenance.
- **1.1:** strom forku (děti, stav, náklady, čas, worktree a diff, výsledek, důvod selhání, `unknown`). Panel paměti rozlišuje `applied`, `pending_merge`, `conflicted` a `pending_review` s akcemi schválit, zamítnout a vrátit changeset.
- Notifikace upozorní na konflikt, který čeká na člověka. Ztráta se nikdy neschová.
- Metriky: délka fronty a čekání na agenta, souběžné běhy, odmítnutí `stale_generation`, `needs_reconciliation`, p99 čekání na zápisový zámek SQLite, dostupnost poolu, velikost WAL, prodleva kurátora (1.1), náklady na skupinu forků, poměr prompt cache read/creation.

---

## 7. Go nebo Rust

**Doporučení: jádro v Go nad SQLite WAL. Přepis do Rustu není schválený a nedoporučujeme ho.** Výkonový profil Crewship (kde běh skutečně tráví čas) zatím chybí. Argumenty níže proto stojí na cizích měřeních a T-F13 je nahradí vlastními.

1. **Úzké hrdlo není CPU orchestrátoru.** Krok agenta trvá sekundy (LLM, tool, start CLI). U SWE-Agenta tvoří Bash a Python 43,8–78,7 % latence[^69]. Týž zdroj (název „A CPU-Centric Perspective on Agentic AI“) ale ukazuje, že úzkým hrdlem může být CPU **pro nástroje**. Pro Crewship to znamená limit v kontejneru crew (S18), ne v orchestrátoru. Jazyk orchestrátoru na tom nic nezmění. Údaj „orchestrace až 9 %“ z arXiv 2607.29069 je **neověřený**. Start `claude -p` 6–8 s je **neověřený**.
2. **Nalezené chyby jsou chyby koordinace a transakcí:** chybějící lease, OFFSET, read-modify-write bez CAS, lineage. Jazyk žádnou neopraví.
3. **Durable engines v Go fungují:** Temporal, Hatchet, Inngest, DBOS-Go, River. Restate (Rust) má kroky v jednotkách ms[^71], ale i Temporal s ~50 ms na aktivitu[^70] je proti LLM zanedbatelný.
4. **SQLite pravděpodobně stačí, zápisová propustnost je ale neověřená.** Go-sqlite-bench[^73] měří jen souběžné čtení, ne zápis. Tvrzení, že jeden WAL zapisovatel zvládne očekávanou zátěž s `synchronous=FULL`, `_txlock=immediate` a poolem 5 spojení, je **neověřené**, dokud neproběhne T-F13. T-F13 musí proběhnout **před rozhodnutím o architektuře 1.1**, ne až před releasem. `BEGIN CONCURRENT` ani Turso MVCC nejsou k dispozici (větev nebo beta)[^72].
5. **Build:** `CGO_ENABLED=0` v celé release matici. Rust knihovna přes cgo by rozbila cross-build a balení pro macOS a Linux.
6. **Přepis ohrožuje správnost.** Grab varuje před přepisem kvůli výkonu[^75]. Discord řešil GC velkého heapu v Go 1.9[^74], ten profil Crewship nemá.

**Kde Rust smysl má:** ohraničená komponenta mimo proces podle vzoru `mooring/`, např. budoucí CRDT co-editing paměťových stránek lidmi (Yrs je už v `mooring`). Go zůstává autoritou pro fencing, trvalé zápisy a receipts. Na sloučení paměti z forků to není.

---

## 8. Rozsah pro 1.0 a později

### Fáze 0: kontrakt 1.0 (povinné)

- Reálné T06/T07 na `CODEX_CLI`, profil 1+1 zapnutý jen po jejich úspěchu. Do té doby sériový režim (agent celkem ≤1).
- **Pořadí fází:** T06/T07 podmiňují jen aktivaci profilu 1+1. Sériovou trvalou frontu napříč chaty (Fáze 1) neblokují. Fronta se dodá a ověří přes T-F01 na reálné vstupní cestě ještě před kvalifikací 1+1.
- Migrace producentů na ledger podle #2643 a kontraktu. Hotovo zčásti: nativní webhooky agenta, plánované běhy agenta a assignments přes společný dispatcher (§3.1). Zbývá: chatbridge, přímý start a query, pumpy assignments mimo dispatcher, pipelines včetně rutin z webhooku. Každá cesta s testem společné admission.
- Automatická reconciliace `needs_reconciliation` po restartu (locator, adopt nebo kill, revokace capability).

### Fáze 1: „5 lidí“ a garantovaná paměť (1.0, cíl při variantě A)

- Trvalá fronta napříč konverzacemi agenta v sériovém režimu, podle §6.2: mailbox s `client_message_id`, trvalé přijetí oddělené od slotu, jediný vlastník spuštění, třída `chat` v ledgeru, UI z B4, pořadí podle kontraktu. Konec `agent_busy` bez fronty v soukromém i skupinovém chatu.
- Autorizační model sdíleného chatu (§6.2) a politika `queue`. Oprávnění se ověřuje při vyzvednutí z fronty a u každé zprostředkované akce.
- `ProfileGuaranteed` ve výchozím stavu, `503 memory_profile_unmet` zachované. Všichni zapisovatelé přes `Mutate`. Odstraněný nudge na `~/.memory`. Konflikt viditelný v UI.
- Jediný bod publikace pro paměť a transkript (§6.7).
- Výmaz a retence (INV-9) nad dnešním modelem, nejdřív ověřená dohledatelnost kopií a obnovy ze zálohy.
- T-F13 (měření SQLite) a měření CPU a RAM kontejneru jako vstup pro 1.1.
- Právní kontrola podmínek předplatného.

**Realisticky:** Fáze 0 je sama velká, protože profil 1+1 dosud neprošel T06/T07 na žádném adaptéru. Kontrakt výslovně říká, že je „dokončené zadání, ne osvědčení hotové implementace“[^k1]. Fáze 1 je proto cíl, ne jistota. Pokud se nestihne, má přednost trvalá fronta napříč chaty a garantovaný profil paměti.

### Fáze 2: paralelismus a sloučení (1.1)

- N>2 chat slotů na agenta za příznakem. N určí T-F13, kapacita kontejneru a limity providera.
- Paměť: čtení potvrzené revize na hranici tahu, vlastní nepotvrzené změny, klíčované operace. Op-log a kurátor jako výzkum s evaluační sadou, návrh změny ADR až po T-F06, T-F14 a T-F19.
- Fork s vlastním životním cyklem (§6.3), snímek historie, worktree, rozpočet skupiny, měření `fork_context`.

### Později

Souběžné tahy v jednom chatu (větvený transkript), `merge`, `steer` a `interrupt`, live propagace nepotvrzené paměti, pool credentials, teplé CLI procesy, E1/E2, atomicita přes víc souborů, CRDT co-editing, další adaptéry v paralelním profilu.

### Akceptační testy

| ID | Test | Fáze |
|---|---|---|
| T06/T07 | Testy kontraktu na reálném `CODEX_CLI`, zvlášť: (a) chat a background téhož agenta se skutečně překrývají v čase, (b) cancel jednoho nezasáhne druhý a jejich HOME, výstup a transkript zůstanou oddělené. Až potom profil 1+1. | 0 |
| T-F01 | **Nejdřív v sériovém režimu.** 5 soukromých konverzací 5 uživatelů pošle zprávu, zatímco slot agenta drží jiný tah. Server každou zprávu trvale přijme a potvrdí, žádná nedostane `agent_busy`. Ztracený ack a nové odeslání se stejným `client_message_id`: jedna zpráva, ne dvě. Restart serveru po ack: zprávy jsou dál ve frontě. Pořadí podle kontraktu §6. Každá odpověď přijde jen do **svého** chatu, mezi chaty nic neprosákne. Plná fronta: výslovné nepřijetí, rozepsaná zpráva v klientovi zůstane. Test zvlášť dokládá, co server přijal a co potvrdil. Totéž pak v profilu 1+1. | 1 |
| T-F02 | 5 lidí v jednom chatu, 20 zpráv souběžně. FIFO, autor správně, nic se neztratí. Kill -9 uprostřed: fronta je po restartu pozastavená a kompletní. | 1 |
| T-F03 | Souběžné zápisy do **sdíleného scope** (agent a crew): 5 běhů udělá 100 appendů do `AGENT.md` a `CREW.md` s náhodnými retry, zároveň konsolidátor a zápis člověka z UI. Každý záznam je v paměti právě jednou, revize v ledgeru odpovídá souboru. | 1 |
| T-F04 | Souběžný replace stejného souboru. Přesně jeden aplikovaný, ostatní `memory_conflict` viditelný v UI. | 1 |
| T-F05 | CLI přímo upraví `~/.memory/AGENT.md`, i při pádu uprostřed běhu. Změna se neztratí ani tiše nepoužije: v 1.0 jako viditelný drift, v 1.1 jako operace `raw_edit`. Test definuje a ověří, **co vidí čtenář** (prompt jiného běhu, `memory.read`, UI) mezi přímou editací a dalším zápisem přes `Mutate`. Očekávání: potvrzenou revizi, ne nepotvrzenou editaci. | 1 / 2 |
| T-F06 | Kill -9 během commitu kurátora. Replay použije uložený changeset, nevolá LLM, výsledek je byte-identický. | 2 |
| T-F07 | SIGSTOP workeru, ztráta leasu, SIGCONT. Ztráta autority se navíc vkládá hookem do tří míst: mezi kontrolu oprávnění a publikaci souboru, mezi publikaci a potvrzení revize a po potvrzení. Totéž pro transkript. Test rozlišuje publikaci s platnou autoritou těsně před expirací leasu (projde a je trvale zaznamenaná) od pokusu po expiraci (odmítne se). Ověří se: zápis bez autority se nepublikuje, **čtenáři** (prompt, `memory.read`, FTS) ho nevidí, **recovery po restartu** ho nedokončí. Žádné volání MCP ani sidecaru po ztrátě leasu neprojde. Runtime je ukončen. | 0 |
| T-F08 | Rutina vytvoří 4 děti, rodič se třikrát restartuje. Vzniknou přesně 4 děti. Dítě v `needs_reconciliation` se po deadline objeví jako `unknown`, bariéra nikdy nečeká bez meze. | 2 |
| T-F09 | Cancel rodiče zruší všechny děti. Cancel dítěte nezastaví sourozence. | 2 |
| T-F10 | Dva forky upravují stejné repo: souběžné commity a fetch, úklid běhu před joinem, pád dítěte. Žádný `index.lock` ani `cannot lock ref`. Worktree přežije do joinu. | 2 |
| T-F11 | Refresh loginu Codexu během běžících instancí. Všechny dostanou nový token, žádná nepřepíše soubor jiné. | 1 |
| T-F12 | Skupina forků s rezervovaným rozpočtem. Rozpočet crew není nikdy překročen. | 2 |
| T-F13 | Zátěž přes `tools/spike-river` se stejným DSN, 8–16 simulovaných běhů s reálnými tvary transakcí (ledger, `Mutate`, transkript, fencing, heartbeaty). Metriky: p99 čekání na zápisový zámek, dostupnost poolu, velikost WAL. Cílové hodnoty se stanoví před během. | 1 |
| T-F14 | Kurátor běží, zatímco přibývají `memory_ops`. Žádná operace se nepřeskočí ani nezdvojí. Čtení kurátora je ReadOnly a nedrží zápisový zámek. | 2 |
| T-F15 | Prefix promptu dvou instancí téhož agenta je byte-identický. Měří se poměr cache read/creation a zneplatnění po commitu paměti. | 2 |
| T-F16 | Fork přenáší approval mode, hooks, tool allowlist a `config_version`. Změna konfigurace během forku se dětí nedotkne. | 2 |
| T-F17 | Výmaz osoby X: data zmizí z kanonické paměti, verzí, transkriptů, výstupů, snímků v HOME včetně lokálních záznamů Codexu v `.codex/`, FTS a (pokud vznikne) logu a changesetů. Obnova ze zálohy smazaná data nevrátí. Replay je deterministický nad tombstonem. | 1 |
| T-F18 | Ve sdíleném chatu se uživatel bez práva pokusí přimět agenta k akci s credentials crew, i bez schvalovacího dialogu, nebo schválit cizí tool call. Akce se nespustí, pokus je v auditu. Dále: oprávnění autora se odebere po potvrzení zprávy a před vyzvednutím z fronty, tah se nespustí. Osobní paměť autora neprosákne do odpovědi viditelné skupině. **Sdílený chat se nevydá bez úspěšného T-F18.** Pro variantu B se navíc ověřuje kapacita a izolace při cílovém N a podmínky providera. | 1 |
| T-F19 | Evaluační sada sloučení paměti: zlatá data s řízenými rozpory (EUR/USD), duplicitami a zneplatněním, inspirace LongMemEval[^93] a LoCoMo[^94]. Metriky: precision a recall detekce rozporů, míra chybného zneplatnění. Pod prahem sémantická fáze jen navrhuje. | 2 |

### Rizika

- **Rozsah 1.0:** T06/T07 na Codexu a migrace producentů jsou samy velké. Fáze 1 může sklouznout.
- **Rozsah vůči požadavku:** varianta A nedá 5 současně generovaných odpovědí. Bez rozhodnutí vlastníka (§1) hrozí, že 1.0 splní jinou představu než jeho.
- **Podmínky předplatného:** spotřebitelské podmínky OpenAI pro EU zakazují zpřístupnit účet jiným[^91]. Použitelnost na model Crewship nejde ze samotných podmínek určit. Profil pro víc uživatelů plánujeme nad API nebo organizačním přístupem.
- **Kontejner crew:** CPU a RAM omezí N dřív než orchestrátor.
- **SQLite:** nezrušitelné čekání na zámek a pool 5 spojení. Bez T-F13 nevíme, kde je strop.
- **Kvalita kurátora (1.1):** závisí na modelu a schématu[^55].
- **E0:** kopie si plně důvěřují. Chybný běh poškodí sourozence.
- **Vendor CLI:** chování při souběhu se mění s verzemi[^76].

### Výslovné ne-cíle pro 1.0

Při variantě A: souběžně generované odpovědi pro víc chatů nad rámec 1+1. N>2 běhů na agenta. Fork. Kurátor a op-log paměti. Automatické sémantické slučování paměti. Bezpečnostní izolace kopií (E1/E2). Souběžné tahy v jednom transkriptu. Steering do běžícího tahu. Automatický merge kódu. CRDT. Rust jádro. Redis, Postgres, Temporal, River. Exactly-once vůči externím službám. CLI `--resume` a `--fork-session`. Claude jako release adaptér.

---

## 9. Otevřené otázky

1. **Rozsah 1.0 (rozhodnutí vlastníka, §1):** varianta A (fronta, pořadí) nebo B (N souběžných odpovědí)?
2. **Op-log a kurátor:** oponentura je ponechává jako výzkum. Návrh změny ADR až po T-F06, T-F14 a T-F19.
3. **Viditelnost paměti mezi instancemi (1.1):** stačí read-committed na hranici tahu plus vlastní nepotvrzené operace, nebo je potřeba live propagace jako v Letta?
4. **Kadence kurátora:** po každé operaci se ztraceným CAS, po N operacích, nebo na join bariéře? Zohlednit náklady na zneplatnění prompt cache (§6.5).
5. **Kolik paměti modelovat jako klíčovaná fakta** (Mastra[^86]), aby LLM merge nebyl potřeba[^68]?
6. **Atomicita přes víc souborů:** `changeset_id` s kompenzací atomickou viditelnost nedává. Je potřeba víc?
7. **Výchozí N (1.1):** otevřené do měření (T-F13, kapacita kontejneru, limity providera).
8. **Výchozí `fork_context`:** brief, summary, plná historie, nebo hybrid? Rozhodnout měřením na stejných úlohách.
9. **Výmaz:** jak dohledat všechny kopie a zálohy. Tombstone, nebo crypto-shredding na klíč osoby, a co s údaji ve sdíleném transkriptu?
10. **Round-robin mezi uživateli uvnitř agenta:** kontrakt ho neurčuje. Produktové rozhodnutí, zda ho přidat k pořadí podle kontraktu §6.
11. **Snímek `.memory` místo symlinku (1.1):** test kompatibility s reálnými nástroji a jednotný pohled pro prompt a `memory.read`.
12. **MCP OAuth:** obnovují se tokeny v každém HOME zvlášť? Refresh není ověřený end-to-end (**neověřeno**).
13. **Osobní paměť ve skupinovém chatu:** jen se souhlasem autora, nebo vůbec?
14. **Graphiti commit-repair** je pár týdnů starý. Přebíráme jen princip?

Uzavřené otázky z revize 1: dosažitelnost `ProfileGuaranteed` z agentích zápisů (host endpoint s capability a generací existuje, §3.1). Prompt cache zčásti (blok paměti je v prefixu, §6.5).

Uzavřené v revizi 3: vztah forku k delegaci (fork má vlastní životní cyklus, stropy delegace sdílí, §6.3). Steering (`Steer` jen zařazuje do dalšího tahu, další vstup jde mailboxem, §6.2). Fronta napříč chaty (uvnitř kontraktu, třída `chat` v ledgeru, UI z B4, §6.2).

---

## 10. Zdroje

Kód Crewship: `origin/main` `8b719b4f9` (revize 2: `ce48055b1`). Cesty jsou uvedené přímo v textu. Dál `git show 7615247cd^:docs/prd/SPIKE-RUN-ISOLATION-E1.md`.

[^k1]: [WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md](WEBHOOKS-AGENT-PARALLELISM-IMPLEMENTATION-1-0.md): release profil `CODEX_CLI` (změna zadání 2026-09-23), §6 kapacita a pořadí, převod producentů, mailbox bez steeringu.
[^k2]: [WEBHOOKS-AGENT-PARALLELISM-MEMORY-1-0-2026-09-10.md](WEBHOOKS-AGENT-PARALLELISM-MEMORY-1-0-2026-09-10.md) §5 (op-log je výzkum 1.1), §7 (1.0 nedělá automatické sémantické slučování).
[^k3]: [ADR-QUEUE-RIVER-SQLITE-2026-09-10](../decisions/ADR-QUEUE-RIVER-SQLITE-2026-09-10.md), tabulka výsledků (500ms kontext vrátil po 5044 ms, managed WAL `wal_autocheckpoint(0)`).
[^1]: https://code.claude.com/docs/en/agent-sdk/sessions
[^2]: https://github.com/anthropics/claude-code/issues/73054
[^3]: https://github.com/anthropics/claude-code/issues/77306
[^4]: https://github.com/anthropics/claude-code/issues/75761
[^5]: https://github.com/anthropics/claude-code/issues/114056 (feature request, popis autora bez logů)
[^6]: https://code.claude.com/docs/en/sub-agents
[^7]: https://github.com/anthropics/claude-code/issues/112411
[^8]: https://github.com/anthropics/claude-code/issues/90943
[^9]: https://code.claude.com/docs/en/agent-teams
[^10]: https://github.com/openai/codex/blob/main/codex-rs/core/src/tools/handlers/multi_agents/spawn.rs (v1, `fork_context`, výchozí false)
[^11]: https://learn.chatgpt.com/docs/agent-configuration/subagents
[^12]: https://github.com/openai/codex/issues/64483 (jedna session, image-heavy, mechanismus od komentátora mimo maintainery)
[^13]: https://github.com/openai/codex/issues/61027
[^15]: https://github.com/openai/codex/blob/main/codex-rs/memories/README.md
[^16]: https://github.com/openai/codex/issues/26684
[^17]: https://openai.github.io/openai-agents-python/sessions/
[^18]: https://docs.langchain.com/oss/python/langgraph/use-time-travel
[^19]: https://docs.langchain.com/langsmith/double-texting
[^20]: https://github.com/langchain-ai/langgraph/issues/8115
[^21]: https://github.com/langchain-ai/langgraph/issues/9676
[^22]: https://github.com/langchain-ai/langgraph/issues/9712
[^24]: https://docs.letta.com/guides/agents/conversations/
[^25]: https://docs.letta.com/guides/agents/multi-agent-shared-memory
[^26]: https://github.com/letta-ai/letta/issues/3366 (zavřeno, označeno jako spam, zamčeno)
[^27]: https://github.com/letta-ai/letta/issues/3388
[^28]: https://docs.letta.com/letta-code/memfs (blog https://www.letta.com/blog/context-repositories vrací 403, jeho podrobnosti neověřeny a závěry nenesou)
[^29]: https://github.com/letta-ai/letta-code/issues/808
[^30]: https://github.com/OpenHands/software-agent-sdk/blob/main/openhands-sdk/openhands/sdk/conversation/base.py
[^31]: https://github.com/OpenHands/software-agent-sdk/pull/6763
[^32]: https://github.com/OpenHands/software-agent-sdk/pull/7325
[^33]: https://github.com/OpenHands/OpenHands/issues/19841
[^34]: https://adk.dev/sessions/state/
[^35]: https://github.com/google/adk-python/issues/8429
[^36]: https://docs.devin.ai/work-with-devin/advanced-capabilities ; https://cognition.ai/blog/devin-can-now-manage-devins (dědění kontextu neověřeno)
[^37]: https://manus.im/docs/features/wide-research (neověřeno, jen tvrzení výrobce)
[^38]: https://github.com/stablyai/orca ; https://github.com/stablyai/orca/pull/62992
[^39]: https://forum.langchain.com/t/a-checkpointer-that-accepts-two-concurrent-writers-still-scores-conformance-level-full/4460
[^40]: https://community.openai.com/t/parallel-response-calls-to-the-same-conversation/1367791 ; https://community.openai.com/t/conversation-locked-even-when-there-is-no-other-process-actually-working-on-that-conversation-while-using-azure-logic-apps/1361903
[^41]: https://developers.openai.com/api/docs/guides/websocket-mode
[^42]: https://claude.com/docs/claude-tag/concepts/how-it-works.md
[^43]: https://claude.com/docs/claude-tag/users/memory.md
[^44]: https://developers.cloudflare.com/agents/communication-channels/chat/chat-agents/
[^45]: https://developers.cloudflare.com/durable-objects/concepts/what-are-durable-objects/
[^46]: https://docs.restate.dev/concepts/services
[^47]: https://docs.temporal.io/design-patterns/entity-workflow.md
[^48]: https://github.com/microsoft/agent-framework/issues/7403
[^49]: https://langchain-ai.github.io/langmem/guides/delayed_processing (ztráta při restartu jen z fóra, neověřeno)
[^50]: https://github.com/getzep/graphiti/pull/2154
[^51]: https://github.com/getzep/graphiti/blob/main/spec/concurrent-group-ingestion.md (krok C7c `save_final` před prvním zápisem, replay bez volání modelu; §6.7: „On a backend with no transaction, a part of the write can be in the graph.“)
[^52]: https://arxiv.org/html/2501.13956
[^53]: https://github.com/getzep/graphiti/issues/2210
[^54]: https://github.com/getzep/graphiti/issues/2159
[^55]: https://github.com/getzep/graphiti/issues/1666
[^56]: https://github.com/mem0ai/mem0/issues/6515
[^57]: https://github.com/mem0ai/mem0/issues/4956
[^58]: https://github.com/mem0ai/mem0/issues/8254
[^59]: https://github.com/mem0ai/mem0/issues/8219
[^60]: https://trychroma.com/engineering/transactions
[^61]: https://github.com/anthropics/claude-code/issues/24130 (zavřeno botem pro neaktivitu, bez reakce maintainera, zamčeno)
[^63]: https://automerge.org/docs/reference/documents/conflicts/
[^64]: https://huggingface.co/papers/2606.17182.md (preprint, jeden nezávislý autor, citlivostní analýza)
[^66]: https://cognition.com/blog/dont-build-multi-agents
[^67]: https://www.anthropic.com/engineering/multi-agent-research-system
[^68]: https://forum.langchain.com/t/git-hub-backend-for-long-term-memory-modifications/4996 (komunitní návrh, neověřeno v produkci)
[^69]: https://arxiv.org/html/2511.00739v2 („A CPU-Centric Perspective on Agentic AI“)
[^70]: https://docs.temporal.io/design-patterns/performance-latency-patterns
[^71]: https://restate.dev/blog/the-anatomy-of-a-durable-execution-stack-from-first-principles/
[^72]: https://www.sqlite.org/src/doc/begin-concurrent/doc/begin_concurrent.md ; https://docs.turso.tech/tursodb/concurrent-writes.md
[^73]: https://github.com/cvilsmeier/go-sqlite-bench (měří jen souběžné čtení)
[^74]: https://discord.com/blog/why-discord-is-switching-from-go-to-rust
[^75]: https://engineering.grab.com/counter-service-how-we-rewrote-it-in-rust
[^76]: https://github.com/anthropics/claude-code/issues/14124
[^77]: https://github.com/openai/codex/issues/46647
[^78]: https://github.com/anthropics/claude-code/issues/79764 ; https://github.com/anthropics/claude-code/issues/110519 ; https://github.com/anthropics/claude-code/issues/112054
[^79]: https://github.com/openai/codex/issues/41682
[^80]: https://learn.chatgpt.com/docs/environments/network-file-systems
[^81]: https://github.com/anthropics/claude-code/issues/58737
[^82]: https://github.com/openai/codex/issues/34648
[^83]: https://github.com/openai/codex/blob/main/codex-rs/core/src/tools/handlers/multi_agents_v2/spawn.rs (v2, `fork_turns`, výchozí `all`, legacy čísla dají plnou historii)
[^84]: https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/memory-strategies.html
[^85]: https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/memory-organization.html (namespace s proměnnými `actorId`, `sessionId`, `strategyId`; původní odkaz `session-actor-namespace.html` končil na rozcestníku)
[^86]: https://mastra.ai/docs/memory/working-memory
[^87]: https://cursor.com/docs/configuration/worktrees
[^88]: https://learn.microsoft.com/dotnet/orleans/grains/request-scheduling (neověřeno v této rešerši)
[^89]: https://docs.dapr.io/developing-applications/building-blocks/actors/actors-overview/ (neověřeno v této rešerši)
[^90]: https://doc.akka.io/ (neověřeno v této rešerši)
[^91]: https://openai.com/policies/eu-terms-of-use/ (aktualizace 16. 1. 2026, sekce Registration and access: „You may not share your account credentials or make your account available to anyone else“; použitelnost na Crewship nutná právní kontrola). Obecné podmínky: https://openai.com/policies/terms-of-use
[^92]: https://www.anthropic.com/legal/consumer-terms (§2, ověřeno v druhém kole oponentury; dopad na Crewship vyžaduje právní kontrolu)
[^93]: https://arxiv.org/abs/2410.10813 (LongMemEval)
[^94]: https://arxiv.org/abs/2402.17753 (LoCoMo)

Další zdroje s nižší jistotou, které závěry nenesou:
- https://github.com/openai/codex/issues/63425, https://github.com/langchain-ai/langgraph/issues/9046, https://platform.claude.com/docs/en/agents-and-tools/tool-use/memory-tool, https://arxiv.org/html/2603.10062v1 (v textu revize 2 necitovány).
- Důvody přepisu Codexu do Rustu jen ze sekundárních zdrojů (https://www.infoq.com/news/2025/06/codex-cli-rust-native-rewrite, **neověřeno**).
- arXiv 2607.29069, jen snippet (**neověřeno**).
- Doba startu `claude -p` ze zrcadel claudeissues.com (**neověřeno**).
- GitHub Copilot coding agent a subagenti Gemini CLI (nezkoumáno).
- Go binding pro Loro (**neověřeno**).

---

## Vypořádání interní revize

Revize 1 obsahovala 3 blokující a 19 závažných připomínek. Vypořádání:

| # | Závažnost | Připomínka | Vypořádání |
|---|---|---|---|
| R1 | blocker | Profil postavený na Claude, kontrakt určuje `CODEX_CLI` | **Opraveno.** §3.1, §6.6, §8: release adaptér `CODEX_CLI`, T06/T07 na Codexu, Claude později. Doplněny body k ověření pro `codex exec`. |
| R2 | blocker | Op-log, kurátor a N na agenta v 1.0 proti rozhodovacímu PRD §5, §7 a cíli 1+1 | **Opraveno.** 1.0 v mezích PRD (1+1, CAS, konflikt v UI). Op-log a kurátor přesunuty do 1.1 jako výslovný návrh změny ADR (§6.4, §9 otázka 2). V revizi 3 op-log a kurátor vráceny do výzkumu (O7). |
| R3 | blocker | Fencing „ve stejné SQLite transakci“ je nesplnitelný, T-F07 slibuje nemožné | **Opraveno.** INV-6 platí jen pro zprostředkované commity (intent a podmíněné potvrzení), plus revokace capability a kill runtime. Okno TOCTOU v `authorizeRun` popsáno s návrhem uzavření. T-F07 přepsán. |
| R4 | major | Chybný popis recovery ledgeru | **Opraveno.** §3.1 a §6.7: `needs_reconciliation` drží kapacitu. Přidána automatická reconciliace do Fáze 0 a chování bariéry s `unknown`. Citace `transition.go:366-382`. T-F08 upraven. |
| R5 | major | Zastaralý popis: host endpoint paměti, I3, `BeginHostChat`, fronta B4 | **Opraveno.** §3.1 doplněno. Otázka „dosažitelnost ProfileGuaranteed“ uzavřena. Fáze 0 zúžena na skutečné mezery. |
| R6 | major | „5 lidí = 5 tahů za sebou“ je špatně, ve skutečnosti `agent_busy` | **Opraveno.** §3.2, S17. Trvalá fronta napříč chaty je hlavní bod 1.0 (§1, §6.2, Fáze 1, T-F01). |
| R7 | major | „Neměnný prefix předaný odkazem“ neplatí | **Opraveno.** §2.2 a §6.1: snímek vyřešeného pohledu, fork jen na hranici tahu, trace nástrojů se nepřenáší. |
| R8 | major | Replace a rewrite v API neexistují, `memdiff` nemá merge, read-your-writes | **Opraveno.** §6.4: nové sekční operace, 3-way merge jako nová práce s testy, báze z `memory_versions`, read-your-writes pro `pending_merge`. |
| R9 | major | Reálné chování SQLite (`_txlock=immediate`, nezrušitelné čekání, pool 5) | **Opraveno.** §3.1, §6.7, S19. Čtení kurátora ReadOnly a stránkované. T-F13 na `tools/spike-river` s metrikami zámku, poolu a WAL. |
| R10 | major | Worktree zmizí při úklidu, sdílené refs, víc repozitářů | **Opraveno.** §6.5: worktree mimo adresář runu, životnost do joinu, serializace refů nebo oddělené klony, víc repozitářů i žádný. T-F10 rozšířen. |
| R11 | major | `fork_group` jako pátý mechanismus fan-outu | **Opraveno.** §6.3: fork = assignment na sebe sama, stropy se počítají společně, join přes `WORK_CREATED`. Otázka uzavřena. V revizi 3 nahrazeno vlastním životním cyklem (O5). |
| R12 | major | Fáze 0 + 1 pro 1.0 nerealistické, sdílený kontejner | **Opraveno.** §8 přepsán: 1.0 = kontrakt 1+1, fronta, garantovaná paměť. N>2, kurátor a fork do 1.1. Sdílený kontejner v §3.2, §6.5, §6.6. |
| R13 | major | Citace Codex `spawn_agent` na v1 místo v2 | **Opraveno.** §4 a [^10]/[^83]: rozlišení v1 `fork_context` a v2 `fork_turns`, legacy čísla dají plnou historii. |
| R14 | major | Výchozí brief odporuje Cognition a Claude Code fork | **Opraveno.** §6.3: výchozí `fork_context` otevřený do měření, rozpor uveden, navržen hybrid. §9 otázka 8. |
| R15 | major | Go-sqlite-bench měří jen čtení | **Opraveno.** §7 bod 4: zápisová propustnost neověřená, T-F13 před rozhodnutím o architektuře 1.1. |
| R16 | major | Codex Memories „append-only kandidáti“ nepotvrzeno, top-N je ztrátový | **Opraveno.** §4 a S3: top-N popsán jako ztrátový. Kurátor Crewship zpracuje všechny operace do watermarku. |
| R17 | major | Chybí právo na výmaz | **Opraveno.** INV-9, §6.4 „Výmaz a retence“, T-F17, §9 otázka 9. |
| R18 | major | Chybí autorizační model sdíleného chatu | **Opraveno.** §6.2 tabulka (identita, schvalování, stop, steer, osobní paměť, audit), T-F18. |
| R19 | major | Chybí AgentCore, Mastra, Cursor, actor frameworky, Copilot, Gemini | **Opraveno zčásti.** AgentCore, Mastra, Cursor a actor frameworky doplněny do §4. Actor frameworky a selhání Cursoru označeny jako neověřené. Copilot a Gemini uvedeny jako mezera rešerše. |
| R20 | major | Chybí měření kvality sloučené paměti | **Opraveno.** T-F19 s metrikami a prahem, odkaz na LongMemEval a LoCoMo. |
| R21 | major | Chybí ToS a limit souběžných sessions předplatného | **Opraveno.** §6.6 a Rizika: nutná právní kontrola a měření, alternativa API klíč. Označeno jako neověřené. |

Drobné připomínky (třídy ledgeru a kurátor mimo sloty, prompt cache a blok paměti v prefixu, dva pohledy na `.memory` a průběžné zachycení rozdílu, regex `run_id` a citace, drift po `approve.go`, kruhová formulace „které fungují“, stale bot u #24130, #114056 bez „oba pushovaly“, Letta #3366 jako spam a optimistické zamykání, Claude Tag přes [^43] a self-hosted, Restate deadlock jako neověřený, Temporal jako doporučení, preprint jako citlivostní analýza, CPU nástrojů z [^69], n = 1 u #64483) jsou zapracovány v §1, §3, §4, §5, §6 a §7.

Při revizi navíc zjištěno, mimo připomínky: kontrakt v 1.0 vylučuje steering do běžícího tahu. Návrh proto změnil výchozí politiku na `queue` a vztah k `steer.go` předal oponentuře (§9 otázka 9).

---

## Vypořádání oponentury (rev. 3)

Oponent ověřil revizi 2 na commitu `3aa1c0929` proti `ce48055b1` a `origin/main` `8b719b4f9`. Šest cílených Go testů prošlo. Reálné T06/T07 nespuštěny, doklad o úspěchu nenalezen. Ze 102 URL odpovědělo 101, blog Letta vrátil 403 a citace AgentCore končila na rozcestníku. Verdikt: přijmout jako podklad pro rozhodnutí, před schválením architektury opravit.

| # | Připomínka | Ověření v `8b719b4f9` | Vypořádání |
|---|---|---|---|
| O1 | „5 lidí najednou“ může znamenat 5 souběžných odpovědí. Fronta to nesplní, odklad vyžaduje rozhodnutí vlastníka. 1+1 až po reálných T06/T07. | Doklad o úspěchu T06/T07 nenalezen. | **Opraveno.** Rámeček ROZHODNUTÍ VLASTNÍKA v §1 s variantami A a B, doporučení A. §1, §8 Fáze 0, Rizika, ne-cíle, §9 otázka 1. |
| O1a | `agent_busy` popsán nepřesně. | Potvrzeno: `bridge.go:1004-1035` (`keepable` jen pro soukromý chat), `:1406-1419` (síťové pokračování zůstává ve frontě). | **Opraveno.** §1 bod 2, §3.2. INV-1 se formálně neporušuje, porušuje se požadavek kontraktu na čekání. INV-1 a T-F01 zvlášť dokládají přijetí a potvrzení. |
| O2 | Fronta uvnitř kontraktu: jediný vlastník, trvalé přijetí oddělené od slotu, třída `chat`, UI z B4, pořadí z kontraktu, round-robin uživatelů jako produktové rozhodnutí. | Potvrzeno: `host_chat_work.go:51-54` (`ErrNoWork` → 429), třída `chat` v `work/work.go:257`, mailbox s `client_message_id` v kontraktu §7, pořadí v kontraktu §6. | **Opraveno.** §3.1, §6.2 případ 1, §6.6 férovost, §8 Fáze 1, §9 otázka 10. Otázka „rozšíření `chatqueue`, nebo nová třída“ uzavřena. |
| O2a | Migrace producentů je částečná. | Potvrzeno: nativní webhooky agenta, plánované běhy agenta a assignments přes společný dispatcher (`webhook_dispatcher_wiring.go:111-120`). Běh rutiny z webhooku řídí pipeline API (`work_items.go:482-484`). | **Opraveno.** §3.1, §3.2, §8 Fáze 0. |
| O3 | Fencing paměti: jediný bod publikace s kontrolou autority včetně leasu, respektovaný čtenáři a recovery. Totéž pro JSONL. Zachovat `503 memory_profile_unmet`. Drift až při dalším `Mutate` nechrání čtenáře. | Potvrzeno: intent → rename → potvrzení (`mutate.go:706-764`). `authorizeRun` kontroluje generaci, ne expiraci leasu (`memory_mutation.go:773-824`). `503 memory_profile_unmet` v `sidecar/memory_write.go:481-487`. | **Opraveno.** §1 bod 6, §3.1, §6.4, §6.7, T-F05, T-F07. Podmíněné `UPDATE … WHERE generation` z revize 2 nahrazeno jediným bodem publikace. |
| O4 | Sdílený chat: oprávnění při vyzvednutí a u každé zprostředkované akce, únik osobní paměti, odebrání oprávnění po potvrzení, další vstup mailboxem. | Potvrzeno: `Steer` vždy jen zařadí pro další tah (`steer.go:89-95`). | **Opraveno.** §6.2 tabulka a politika `steer`, T-F18. Otázka ke steeringu uzavřena, přidána otázka 13 k osobní paměti ve skupině. |
| O5 | Fork potřebuje vlastní životní cyklus. Assignment na sebe se odmítá, `WORK_CREATED` není obecný join. Popis persistence CLI je chybný. | Potvrzeno: `assignments_run.go:342-345`. `WORK_CREATED` je jen hodnota výsledku (`outcome.go:34`), trvalý join nad ní dělá jen issue engine (`orchestrator_run.go:1678`, `mission_tasks_planning.go:251`). `codex exec --json` bez `--ephemeral` (`adapter_codex.go:53`), `--no-session-persistence` jen u Claude (`adapter_claude.go:116`). | **Opraveno.** §1 bod 7, §2.2, §3.1, §6.1, §6.3, §6.7, §8 Fáze 2. Lokální záznamy Codexu přidány do výmazu a T-F17. |
| O6 | Akceptační testy: T-F01 nejdřív sériově, T06/T07 zvlášť pro souběh a izolaci při cancel, T-F03 sdílený scope, T-F05 co vidí čtenář, T-F07 injekce ztráty autority. | — | **Opraveno.** Tabulka v §8: nový řádek T06/T07, přepsané T-F01, T-F03, T-F05, T-F07, rozšířené T-F17 a T-F18. |
| O7 | 1.1: op-log a kurátor jako výzkum. Začít potvrzenou revizí na hranici tahu, vlastními nepotvrzenými změnami a klíčovanými operacemi. Kurátor v ohraničených dávkách, sémantické konflikty k člověku. `changeset_id` není atomická viditelnost. Výmaz nejdřív dohledatelnost a zálohy. N, `fork_context` a snímek `.memory` otevřené do měření. MCP OAuth neověřen. Rust neschválen, chybí výkonový profil. | — | **Opraveno.** §1 bod 5, INV-4, §6.3, §6.4 (1.1 bez op-logu, kurátor jako výzkum, dávky, člověk u konfliktů, výmaz, snímek `.memory`, víc souborů), §6.5, §6.6, §7, §8, §9. |
| O8 | Zdroje: AgentCore, Letta 403, Graphiti, Codex Memories top-N, Letta LWW, bezeztrátovost jen přes T-F06/T-F14/T-F19, podmínky providera. | AgentCore: přesná stránka `memory-organization.html` dohledána. Graphiti spec: `save_final` před zápisem a replay bez modelu potvrzeny, stejně jako věta o částečném zápisu bez transakcí. Podmínky OpenAI pro EU: zákaz sdílení údajů a zpřístupnění účtu potvrzen. | **Opraveno.** [^28], [^51], [^85], [^91], řádky Graphiti a Letta v §4, §6.4, §6.6, Rizika. Profil pro víc uživatelů plánován nad API nebo organizačním přístupem. |

**Nepotvrzené nebo upřesněné body oponentury.** Všechny body se v `8b719b4f9` potvrdily. Upřesnění: (1) „Send again“ v soukromém chatu podle komentáře v `bridge.go:1004-1009` přehraje uloženou zprávu. Že nevznikne duplicita, studie přebírá z oponentury, cílený test na to v rámci revize neběžel. (2) Že Codex bez `--ephemeral` v našem nasazení skutečně zapisuje záznam session do `.codex/` HOME běhu, nebylo ověřeno spuštěním. Studie to proto formuluje jako „může“ a přidává to do T-F17. (3) Pro Anthropic zůstává obsah podmínek k víc uživatelům neověřený.

## Vypořádání druhého kola oponentury (rev. 4)

Verdikt oponenta: revize 3 (`6b667e6ab`) schválena jako podklad pro rozhodnutí vlastníka. Doporučena varianta A a sériová trvalá fronta už před kvalifikací 1+1. Varianta B řeší souběžné odpovědi. Fork a slučování paměti vyžadují vlastní rozhodnutí o rozsahu.

| # | Připomínka | Vypořádání |
|---|---|---|
| P1 | T-F01 přes reálnou vstupní cestu. T06/T07 podmiňují jen aktivaci 1+1, nesmí vypadat jako blokace sériové fronty. | **Opraveno.** §8 Fáze 0, odstavec „Pořadí fází“. |
| P2 | Trvalý záznam bodu publikace pro paměť a transkript. T-F07 rozlišit publikaci těsně před expirací od pokusu po expiraci. Legacy fallback omezit na režim bez povinné garance. | **Opraveno.** §6.4 a T-F07. |
| P3 | Sdílený chat podmínit T-F18 včetně úniku osobní paměti a odebrání oprávnění po přijetí. Pro variantu B ověřit kapacitu, izolaci při cílovém N a podmínky providera. | **Opraveno.** T-F18. |

**Dříve neověřené body, nyní ověřené oponentem:**
1. `TestCrossSurfaceBusySavesThePersonsMessage` prošel na `8b719b4f9`: „Send again“ v soukromém chatu zachová právě jeden záznam uživatelské zprávy.
2. codex-cli 0.175.0 s izolovaným `CODEX_HOME` vytvořil bez `--ephemeral` jeden rollout JSONL, s `--ephemeral` žádný. Úklid v kontejneru Crewshipu dál patří do T-F17.
3. Spotřebitelské podmínky Anthropic §2 zakazují sdílení přihlašovacích údajů a zpřístupnění účtu jiným osobám. Dopad na Crewship vyžaduje právní kontrolu.
