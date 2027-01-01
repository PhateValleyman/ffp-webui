# Changelog

## 2.1.0 — 2027-01-01

- Python backend rozdělen z monolitu do modulů (`ffp_webui_common`, `ffp_webui_terminal`, `ffp_webui_backend`, `ffp_webui_handler`, `ffp_webui_routes_*`); API beze změny, `build.sh` stageuje nové moduly a má zpět exec bit.
- Opraveno živé `GET /api/env` (volání `env_values` na špatném objektu) a ADB nahrání archivu (neexistující funkce + staging v state adresáři), obojí s regresními testy.
- Go backend dotažený na plnou paritu s Python API (111 cest / 116 tras, dříve 19 cest): soubory a archivy, balíčky a Zypkg, systém/služby/env/uživatelé/SSH/SSHFS/tweaks/power, PTY terminál, ADB, Luanti vč. vlastní SQLite implementace, Rclone bridge a GitHub self-update. Jen Go standardní knihovna; limity: XZ přes externí `xz`, Luanti `.tar.xz` import a katalogové `ftp://` Go neumí, nebezpečné tvary `auth.sqlite` Go odmítne bez mutace.
- Sdílený API kontrakt a contract testy pro oba backendy; Go `/api/health` vrací verzi, neznámé `/api` trasy vrací 405 s verzí serveru jako Python.
- Ověřeno lokálně (141 Python testů, Go testy vč. race, vet, demo smoke, ARMv5 cross-build jako compile-check). Na fyzickém NSA320 neověřeno.
- Vydání už negeneruje `SHA256SUMS` manifest; místo něj `build.sh` a release workflow přibalují samostatnou Go binárku `ffp-webui-<verze>-go-armv5-UNVERIFIED` (linux/arm, GOARM=5) vedle Python balíčku.

## 2.0.0 — 2026-12-26

- Nový tmavý Umbrella vzhled jako výchozí motiv (charcoal, červeno-bílý akcent, originální geometrická značka v SVG), světlý motiv zachován. Žádné externí fonty ani requesty.
- Záložky terminálu: `aria-controls`, roving tabindex, šipky/Home/End.
- Luanti port validován jako celé číslo 1–65535 na frontendu i backendu (desetinné hodnoty se odmítají místo tichého zkrácení).
- ADB zrcadlení: při předpokládané vypnuté obrazovce (po klávese Uzamknout/probudit) zůstává aktivní jen tato klávesa; ostatní ovládání, gesta, klávesnice i text se deaktivují.
- Patička: verze + `by PhateValleyman`.
- Backend API a bezpečnostní pravidla beze změny. Na fyzickém NSA320 neověřeno.

## 0.12.3 — 2026-10-26

- ADB obrazovka nyní podporuje fullscreen na celé kartě, včetně dostupného ovládání při zobrazení přes celou obrazovku.
- Přidáno best-effort tlačítko klávesnice: otevření znovu klepne na poslední zvolené místo, skrytí odešle Zpět a může provést navigaci, pokud klávesnice vidět není.
- Přidány hardwarové klávesy pro power/uzamknutí a hlasitost nahoru/dolů, směrové swipe šipky a gesto stažení Rychlého nastavení z horního okraje.
- Rozšířeny ADB regresní testy o pevnou mapu keycodů, UI klávesnice, fullscreen ovládání a směrová gesta.

## 0.12.2 — 2026-10-26

- Výchozí cesta uživatelských dat Luanti nyní míří na `/ffp/home/root/.minetest`; předchozí automatický default `.minetest/data` se migruje na kořen jen při standardním rozložení přímých podsložek. Vlastní cesty se zachovají a překryvy se dál odmítají.
- Výpis modů načte konfiguraci vybraného světa jednou pro celý seznam; stav jednotlivých modů zůstává odvozený z `load_mod_<název>`.
- Přidány regrese pro bezpečnou migraci cest, zachování vlastních umístění, jednorázové načtení `world.mt` a odmítnutí přepsání existujícího světa při vytvoření či importu.

## 0.12.1 — 2026-10-26

- Ve všech kartách jsou potvrzení akcí sjednocena do přístupného dialogu s tlačítky Zrušit a pojmenovaným potvrzením. Nahrazeno je i všech 42 bran vyžadujících opsání slova či fráze; běžné vstupní prompty zůstávají.
- Dialog zachovává upozornění a podrobnosti akce, lze jej ovládat klávesnicí, výchozí fokus je bezpečně na Zrušit a Enter nemůže odeslat skrytý formulář. Serverové kontroly a potvrzovací payloady zůstávají beze změny.
- Přidány regresní testy dialogu a kontraktu; žádná instalace ani změna na cílovém NASu nebyla provedena.

## 0.12.0 — 2026-10-25

- Přidáno ADB zrcadlení obrazovky bez `scrcpy` či instalace na Androidu: živý náhled v prohlížeči, klepnutí/tažení, navigační klávesy Zpět/Domů/Nedávné a omezený textový vstup.
- Snímání přes `adb exec-out screencap -p` je omezené časem, velikostí i rozměry, snímek se nepersistuje a náhled se obnovuje přibližně jednou za sekundu. Zpracovávané vstupy používají pevnou allowlistu a validované souřadnice.
- Read-only test na cílovém NSA320 potvrdil, že ADB 1.0.32 vrací platný PNG snímek připojeného tabletu. Nebyl odeslán žádný vstup do zařízení a WebUI v0.12.0 nebylo na NAS instalováno.

## 0.11.0 — 2026-10-25

- Přidána samostatná správa Zypkg přes lokální `zysh -e`: čtecí dotazy ukazují původní výstup firmwaru; instalace, aktualizace, povolení/zakázání a odebrání používají pouze pevný seznam příkazů a vyžadují přesné potvrzení.
- FFP `funpkg` a `slacker` zůstávají oddělené. WebUI nevolá `zysh-cgi`, neprovádí automatické změny Zypkg a nepředstírá parsování neověřeného formátu katalogu.
- Během vývoje byly ověřeny pouze dostupné read-only příkazy na cílovém NSA320; žádná Zypkg instalace, aktualizace, změna stavu ani odebrání nebyly spuštěny. Mutující operace v rozhraní proto nebyly na NASu ověřeny.

## 0.10.0 — 2026-10-25

- Karta Balíčky odlišuje nativní Zypkg správu od FFP `funpkg`/`slacker` a nabízí přímé odkazy na dvě stránky firmware Zyxel. Volání neověřeného CGI protokolu není povoleno; instalaci Zypkg dál provádí firmware.
- FFP-WebUI automaticky kontroluje stabilní GitHub vydání a stáhne pouze ověřený FFP-WebUI `.txz` do stagingu; instalaci lze ručně spustit v prohlížeči. Na cílovém NASu byla v0.10.0 instalována přes `funpkg -i`, po restartu potvrzena přes health endpoint a následně vrácena z ověřené zálohy na původní v0.9.4; obě konfigurační položky zůstaly zachovány.
- Živý aktualizátor načetl GitHub Releases API; download-only test stáhl v0.9.5 do izolovaného dočasného stagingu, ověřil SHA-256 a neinstaloval ji. `funpkg -u` pro nový archiv přitom hlásí „Not installed“ i při existující starší verzi, proto updater používá `-i` a ověřuje přesný záznam v `funpkg -q .`. Zypkg aktualizace firmwaru zůstávají oddělené.

## 0.9.5 — 2026-10-25

- Luanti accepts `/ffp/home/root/.minetest` as `user_path` only when games, worlds, mods and skins are its immediate matching subdirectories; unrelated overlaps, nested paths and symlink aliases remain rejected.
- Added regression coverage for the supported root layout and rejected nested/symlinked layouts. The NAS was not changed or tested.

## 0.9.4 — 2026-10-25

- Luanti game IDs now follow engine rules: the folder name is used with a trailing `_game` removed (so `minetest_game` is `minetest`); legacy IDs from `game.conf` `aliases` resolve safely. A free-form `id` key is not treated as an ID.
- Game listing and world selectors expose canonical IDs. World creation and game changes save canonical IDs, and server start resolves legacy aliases and fails closed for missing or ambiguous games.
- Added regressions for the reported NAS folders/worlds, aliases, `_game` normalization and ambiguous matches. The NAS was not changed or tested.

## 0.9.3 — 2026-10-25

- Opraven výpis modů: jejich stav se čte z `load_mod_<název>` ve `world.mt` vybraného světa; bez záznamu je nový mod označen jako vypnutý a bez vybraného světa jako neznámý.
- Release obsahuje instalační `.txz`, README, zdrojový archiv a manifest SHA-256. NAS nebyl tímto vydáním měněn.

## 0.9.2 — 2026-10-25

- Luanti lze spustit pod vybraným existujícím systémovým účtem včetně `root`.
- Ukládání cest má samostatnou validaci a nevyžaduje výběr hry, světa ani servisního účtu; při neúspěšném zápisu zůstane aktivní i uložené nastavení beze změny.
- Běžné chyby souborového systému při ukládání se vracejí s konkrétním důvodem místo obecného hlášení.
- Zachovány výchozí cesty z 0.9.1. Ověření cílového NASu nebylo provedeno.

## 0.9.1 — 2026-10-25

- Rozděleno ukládání Luanti cest od úplného nastavení: cesty lze uložit před výběrem hry, světa nebo servisního účtu.
- Výchozí cesty odpovídají rozložení z NAS: `/ffp/bin/luantiserver`, `/ffp/etc/luanti/minetest.conf`, `/ffp/home/root/.minetest/games`, `worlds`, `mods`, `skins` a `data`.
- Předchozí automaticky zvolené výchozí cesty se migrují na nové hodnoty; vlastní cesty se zachovávají.
- Podporují se symlinkované nadřazené FFP home adresáře, přičemž překryvy s interním stavem WebUI se kontrolují po vyhodnocení skutečné cesty.
- Ověření: Python unit testy, Go testy, syntaxe frontendu/backendu, HTTP smoke test a kontrola SHA-256. Cílový NAS nebyl aktualizován.
