# FileES release publishing

> **Komendy krok po kroku:** `HOWTO-BUILD-SERVER-BUNDLE.md`. Przykłady poniżej
> pokazują klucz pod `$HOME/.signify/filees-release.pub` — to ścieżka z maszyny
> **podpisującej**. Na hoście budującym klucz publiczny bierze się z kopii
> roboczej `FILEES-BIN/FILEESrelease.pub`; klucze w `cmd/*/assets/release.pub`
> są zaślepkami i build je odrzuca.

Publikacja rozdziela maszynę budującą od maszyny podpisującej. Prywatny klucz
release nie może znajdować się na build hoście, VM testowej ani w repozytorium.

Od poprawki po r1756 kompilacja wymaga co najmniej Go 1.26.6, zgodnie
z go.mod. Nie obniżać tego wymagania: obejmuje poprawki bezpieczeństwa
biblioteki standardowej. Przed podpisem sprawdzić wersję narzędzia przez
`go version` i przeskanować gotowego demona oraz GUI za pomocą
`govulncheck -mode=binary`. Ten skan nie obejmuje bibliotek runtime'u C.

## 1. Deterministyczny manifest

Produkcyjny build klienta przyjmuje wyłącznie publiczny trust root:

```sh
FILEES_RELEASE_PUBKEY="$HOME/.signify/filees-release.pub" \
FILEES_RELEASE_KEY_ID="release-2026-a" \
./packaging/build-gui.sh linux-amd64
```

Obie zmienne muszą wystąpić razem. Build odrzuca placeholder i nie zna żadnej
ścieżki ani zmiennej private key. Publiczny klucz jest kodowany base64 i
wstrzykiwany do binarki daemona przez linker; źródłowy placeholder i WC nie są
modyfikowane. `build-gui.sh` tworzy katalog bundla oraz deterministyczny
`filees-client-linux-amd64.tar.gz` przez `filees-release-bundle`: sortowane
ścieżki, uid/gid i czas równe zero, tryby 0755/0644, bez symlinków i plików
specjalnych.

Kandydat klienta Windows powstaje na hoście budującym bez klucza prywatnego:

```sh
FILEES_BIN_WC="$HOME/FILEES-BIN" \
RELEASE_ID=r826 SEQUENCE=826 SECURITY_EPOCH=1 \
KEY_ID="release-2026-a" CHANNEL=alpha \
./tools/prepare-client-release-windows.sh
```

Skrypt buduje dokładnie tę samą parę, którą później konsumują MSI i
self-update, oraz zapisuje manifest pod
`releases/<id>/desktop/windows-amd64/manifest.json` i neutralny kandydat jako
`releases/<id>/channel.v2.json`. Nie podpisuje i nie dotyka `channels/`.
Wails powstaje z tagiem `production` i subsystemem `windowsgui`, więc binarium
z kanału nie otwiera okna konsoli przy starcie z nadzorcy.
Jeżeli istniejący kanał v2 zawiera inną platformę ze starszego release'u,
przygotowanie kończy się odmową. Tego wpisu nie można przepisać: każdy manifest
musi powtarzać tożsamość nowego envelope. Przed wspólnym kanałem Windows+Linux
obie platformy trzeba złożyć pod jednym `release_id` i dopiero wtedy podpisać.

Produkcyjny build serwera również przyjmuje wyłącznie publiczny trust root:

```sh
FILEES_RELEASE_PUBKEY="$HOME/.signify/filees-release.pub" \
./packaging/build-server.sh openbsd-amd64
```

Klucz jest wstrzykiwany wyłącznie do `filees-install`. Build odrzuca placeholder
i nie zna nazwy ani ścieżki klucza prywatnego.

Polityka binariów OpenBSD jest wersjonowana w
`packaging/server/openbsd-binary-policy.json`. Każdy target ma jawny `owner`,
`group` i pełny tryb POSIX, w tym set-id:

```json
{
  "platform": "openbsd-amd64",
  "files": [
    {
      "source": "bin/filees-admin",
      "target": "{sbin_dir}/filees-admin",
      "kind": "binary",
      "mode": "4511",
      "owner": "_filees-state",
      "group": "wheel"
    }
  ]
}
```

`sequence` i `security_epoch` są **obowiązkowe i niezerowe**. `sequence` rośnie
o jeden z każdym publikowanym wydaniem i nigdy nie jest ponownie użyty dla innego
`release_id`. `security_epoch` podnosi się wyłącznie wtedy, gdy wydanie naprawia
coś, czego starsze wydanie nie może cofnąć — po podniesieniu epoki instalator
odmówi zejścia poniżej niej nawet dla wydania o wyższym `sequence`. Bez tych
liczników poprawnie podpisane, ale stare wydanie z załataną już podatnością
byłoby przyjęte jak zwykła aktualizacja (podpis dowodzi autentyczności, nie
świeżości). Plik kanału musi powtórzyć obie wartości — instalator odrzuca
rozjazd między kanałem a manifestem. Świadome cofnięcie wymaga jawnego
`filees-install --allow-rollback` i jest głośno logowane.

Generator nie przyjmuje digestów od operatora. Czyta każdy regularny plik z
payloadu, odrzuca traversal, wyjście przez symlink, powtórzone targety oraz
nieznane pola specyfikacji. To samo źródło może celowo zasilać dwa targety o
różnych granicach uprawnień (np. recovery entry i authorize). Wpisy sortuje po
`source`, a następnie `target`; nie dodaje bieżącej daty, dlatego identyczne
wejście daje identyczny manifest.

```sh
FILEES_BIN_WC="$HOME/FILEES-BIN" \
FILEES_RELEASE_PUBKEY="$HOME/.signify/filees-release.pub" \
RELEASE_ID=r178 SEQUENCE=178 SECURITY_EPOCH=1 \
./tools/prepare-server-release.sh
```

Serwer dla Linuksa to osobne wydanie i osobny kanał (decyzja 2026-10-02).
Osobny kanał nie znaczy „rzadziej”: każde wydanie serwera z poprawkami
dotyczącymi obu platform przygotowuje się dla obu (Linux wymaga hosta Linux
albo `FILEES_PAM_MODULE`). Skrypt kończy się uwagą `NOTE:`, gdy drugi tor
jest starszy od bieżących źródeł, i podaje liczbę linii „Co nowego [server…”
od jego rewizji. Tak `alpha-linux` przez trzy tygodnie (r1965 → r2284) nie
miał poprawek bezpieczeństwa r2184.

```sh
PLATFORM=linux-amd64 RELEASE_ID=r1840-server-linux SEQUENCE=1 SECURITY_EPOCH=1 \
./tools/prepare-server-release.sh
# podpis: RELEASE_ID=r1840-server-linux CHANNEL=alpha-linux ./tools/release-sign-and-publish.sh
```

Kandydatem jest wtedy `releases/<id>/channel-linux.json`, a szkic notatek
porównuje z `channels/alpha-linux.json`. Budowa wymaga Linuksa (moduł PAM)
albo `FILEES_PAM_MODULE`.

Skrypt wymaga czystej WC źródeł i czystej WC `FILEES-BIN`, aktualizuje obie do
HEAD, buduje binaria z kluczem publicznym, generuje manifest schema v2 oraz
`releases/<id>/channel.json`. Kandydat jest neutralny względem kanału. Następnie
operator recenzuje i commituje **wyłącznie** niezmienny katalog
`releases/<id>`. Katalog `channels/` pozostaje w tym commicie nietknięty.

Manifest serwera schema v2 jest konsumowany przez `filees-install`. Klientowe
instalatory Linux/MSI/Android pozostają własnymi wykonawcami lifecycle'u; ich
artefakty są związane wspólnym wielokomponentowym release envelope v2, zamiast
otrzymywać serwerowe pola `target`.

Envelope klienta ma ścisły schemat i wskazuje manifest każdego
`component/platform`. Przykład kanału:

```json
{
  "schema_version": 2,
  "release_id": "r188",
  "sequence": 188,
  "security_epoch": 1,
  "key_id": "release-2026-a",
  "expires_at": "2026-08-22T00:00:00Z",
  "components": [
    {
      "name": "desktop",
      "platform": "linux-amd64",
      "manifest": "releases/r188/desktop/linux-amd64/manifest.json"
    }
  ]
}
```

Manifest v2 musi powtórzyć `release_id`, `sequence`, `security_epoch`, `key_id`,
`component` i `platform`, podać wersję oraz dokładny rozmiar i SHA-256 każdego
artefaktu. Dla nowego Windows MSI są to bundel aktualizatora
(`kind=bundle-native-files`, od 2026-10-01) i MSI
(`kind=installer`) z tych samych binarek.
Pierwsze przejście ze starszej instalacji wymaga MSI: jej aktualizator
odmawia nowego kind przed podmianą, bo nie potrafi przenieść całego runtime'u
SVN. Nie oznaczać nowej paczki jako `bundle`, nie dodawać drugiego artefaktu
o tym kind jako obejścia. Linux i wcześniejsze Windows mają kind `bundle`;
Linux oraz Store nadal korzystają z własnego embedded runtime'u.
Kanał i manifest są podpisywane oddzielnie tym samym zaufanym kluczem. Nie wolno
ponownie użyć sequence dla innego release ani go obniżyć; zainstalowany klient
utrzymuje trwały high-water mark.

## 2. Podpisanie offline

Na dedykowanej maszynie podpisującej, w czystej i aktualnej WC FILEES-BIN.
Przy zmianie promotora przygotowujący wydanie aktualizuje i commituje jego
kopię `FILEES-BIN/tools/release-sign-and-publish.sh` ze źródeł; przed
przekazaniem do podpisu sprawdza zgodność obu plików. Sam update FILEES-BIN
nie pobiera zmian skryptu z repozytorium źródeł. Właściciel podpisuje
wydanie dopiero z aktualną kopią promotora.

```sh
FILEES_BIN_WC="$HOME/FILEES-BIN" \
SIGNIFY_SEC_KEY="$HOME/.signify/filees-release.sec" \
SIGNIFY_PUB_KEY="$HOME/.signify/filees-release.pub" \
RELEASE_ID=r178 CHANNEL=alpha ./tools/release-sign-and-publish.sh
```

Skrypt wybiera z release’u wcześniej zrecenzowany kandydat kanału, podpisuje
każdy manifest, natychmiast weryfikuje podpisy kluczem publicznym, a następnie
kopiuje kandydat do `channels/` i podpisuje go. Nowe podpisy manifestów, kanał
i jego podpis trafiają do **jednego commita SVN**. HEAD nie ma więc okna, w
którym wybrany kanał wskazuje na niepodpisany release. `CHANNEL` nie ma wartości
domyślnej i musi być jawnie ustawiony na `alpha`, `beta` albo `stable`
(serwer Linux: `alpha-linux`, `beta-linux`, `stable-linux`; Android: `android`; osobny CLI: `cli`). Ten sam
release można później promować do kolejnego kanału bez przebudowy payloadu.
Pierwsze podpisanie nowych manifestów desktopu odbywa się wyłącznie dla alpha.
Beta i stable wymagają istniejących poprawnych podpisów wszystkich manifestów;
nie podpisują brakującego manifestu jako efekt uboczny awansu.
Zasady zamrożenia bety i warunek trwałego wyboru kanału desktopu:
[RELEASE_CHANNELS.md](RELEASE_CHANNELS.md).
Jeśli release jest już podpisany i promowany, wykonanie jest no-op; istniejący
niepoprawny podpis manifestu powoduje fail closed zamiast nadpisania historii.

## 3. Przejęcie istniejącego serwera

Po jednorazowym wdrożeniu bundla z produkcyjnym kluczem i opublikowaniu release’u
bazowego uruchom na OpenBSD:

```sh
filees-install -c /etc/filees/install.conf --adopt r178
filees-install -c /etc/filees/install.conf --check
```

`--adopt` nie pobiera ani nie podmienia payloadu. Wymaga idealnej zgodności
SHA-256, właściciela, grupy i pełnego trybu każdego pliku z podpisanym
manifestem, po czym zapisuje release i high-water mark. Dzięki temu istniejący
serwer przechodzi pod zarządzanie bez uruchamiania zadań pierwszej instalacji.
Każdy późniejszy `--apply` najpierw zapisuje trwały journal kompletnych
pre-image; po przerwaniu zasilania kolejna komenda automatycznie odtwarza całą
poprzednią wersję albo usuwa journal już zatwierdzonego upgrade’u.

## 4. Odbiór klienta i test regresyjny

Po publikacji produkcyjny klient z odpowiednim embedded keyringiem powinien:

1. pokazać badge nowej wersji dopiero po weryfikacji envelope i manifestu;
2. zwrócić dry run bez modyfikacji filesystemu;
3. przed apply ponownie rozwiązać wydanie i pokazać natywne potwierdzenie;
4. sprawdzić rozmiar i SHA-256 bundla przed ekstrakcją;
5. uruchomić istniejący instalator platformowy i dopiero po sukcesie zapisać
   high-water mark;
6. zwolnić blokadę GUI przed uruchomieniem nowej binarki.

Reprodukowalne E2E jest częścią `go test ./internal/clientupdate`. Tworzy lokalne
repo SVN, podpisuje release testowym kluczem w formacie OpenBSD signify, wykonuje
rzeczywisty `packaging/linux/install-user.sh` w izolowanym HOME i potwierdza
odmowę rollbacku, złego podpisu oraz artefaktu o niezgodnym SHA-256. Testowy
klucz powstaje wyłącznie w katalogu tymczasowym i nie jest trust rootem wydania.

## Podpis: pomyłka w haśle i rozmiar WC (2026-09-25)

`release-sign-and-publish.sh` robi wszystkie podpisy w katalogu tymczasowym;
błędne hasło jest pytane ponownie (3 próby na podpis), a WC zmienia się
dopiero, gdy istnieją i weryfikują się wszystkie. Pomyłka nie zostawia już
WC w stanie, którego skrypt odmawia („local or unversioned changes”). Gdyby
jednak WC zostało zmienione: `svn revert -R .` i usunięcie plików `?`
wskazanych przez `svn status`.

`tools/prune-release-history.sh` trzyma w HEAD FILEES-BIN 5 najnowszych
wydań każdego rodzaju (desktop, `-server`, `-beta`…) oraz każde wskazane przez
kanał; starsze usuwa z HEAD (historia repozytorium je zachowuje; przywrócenie:
`svn copy URL/releases/rNNNN@REV URL/releases/rNNNN`). Domyślnie próba,
`APPLY=1` usuwa i zatwierdza. Pierwsze przycięcie: FILEES-BIN r180, 80 → 22
wydań, `releases/` 7,2 → 2,4 GB.


Od 2026-09-27 promotor automatycznie uruchamia retencję `KEEP=5 APPLY=1`
po udanym commicie publikacji, także przy ponowieniu już opublikowanego
wydania. Limit dotyczy każdej rodziny nazw osobno (desktop bez sufiksu,
`-server`, `-beta`, `-stable`, `-android`); starsze cele wszystkich aktywnych
kanałów są dodatkowo chronione. Pięć obejmuje najnowsze wydanie, nie pięć
poprzedników. Usunięcie z HEAD jest osobnym commitem po promocji, a historia
SVN zachowuje artefakty. `svn cleanup --vacuum-pristines` usuwa niepotrzebne
kopie bazowe z lokalnej WC. Inne istniejące WC muszą wykonać `svn up` i takie
cleanup; repozytorium serwerowe nadal przechowuje historyczne rewizje.
Nieudany podpis/promocja nie uruchamia retencji. Błąd późniejszego sprzątania
jest zgłaszany z informacją, że publikacja już się udała; ponowienie promotora
po usunięciu przyczyny ponawia sprzątanie. Lokalne zmiany blokują retencję.

## Alfa Windows: pomocnik kotwicy w paczce (od 2026-09-28)

Od kontroli zgodności z 2026-09-29 nowy demon wymaga w odpowiedzi helpera
`version` także bazowej wersji produktu zgodnej z własną, schematu i funkcji.
Nie wydawać samego demona z dawną binarką CFAPI bez pola wersji: punkty
pozostaną na dysku, ale ich obsługa będzie niedostępna. Budowa helpera czyta
`VERSION`, a skrypt sprawdza zgodność odpowiedzi z tym plikiem. Numer rewizji
SVN nie zastępuje schematu ani flag funkcji przy ocenie zgodności.

Alfa Windows wymaga `FILEES_CFAPI_HELPER` — `filees-cfapi.exe` zbudowanego
przez `packaging/windows/build-cfapi-helper.ps1` (statyczny runtime C, tylko
biblioteki systemowe, sprawdzane `dumpbin`):

```powershell
$bt = 'C:\Program Files (x86)\Microsoft Visual Studio\2022\BuildTools'
& packaging\windows\build-cfapi-helper.ps1 `
  -CMake "$bt\Common7\IDE\CommonExtensions\Microsoft\CMake\CMake\bin\cmake.exe" `
  -OutputDir dist\cfapi-helper `
  -Dumpbin "$bt\VC\Tools\MSVC\14.44.35207\bin\Hostx64\x64\dumpbin.exe"
```

potem `FILEES_CFAPI_HELPER=dist/cfapi-helper/filees-cfapi.exe` obok
`FILEES_NATIVE_RUNTIME` przy `tools/prepare-client-release-windows.sh`.
Paczka niesie `bin/filees-cfapi.exe`, samoaktualizacja instaluje go jako plik
opcjonalny, MSI ma komponent tylko wtedy, gdy paczka go zawiera. Beta i
stable (`nocfapi`) odmawiają paczki z pomocnikiem.

Od 2026-10-06 alfa Windows wymaga także prywatnego runtime SVN z warunkowym
wykluczeniem i wznowieniem. Zbuduj go przez
`packaging/windows/build-conditional-svn-runtime.ps1`, a uzyskany nowy prefix
przekaż do `stage-native-runtime.ps1`. Nie zmieniaj zainstalowanego SDK.
Składanie alfy uruchamia kontrolę `--anchor-release`: pełny inwentarz i źródła
C, oba aktualne źródła modyfikacji biblioteki oraz rzeczywiste odpowiedzi
helperów. Brak funkcji bound/resume/Idle, wymaganej cechy CFAPI
`remote_tree_v1` albo niezgodna wersja CFAPI przerywa
budowę przed spakowaniem nowego demona. Beta/Store/Linux nie wymagają tej
biblioteki; jeśli staging zawiera modyfikację, jej źródła także muszą być
aktualne. Próby przerwania `filees-release-probe.exe` nie należą do payloadu.
To kontrola zgodności zestawu, nie zastępstwo podpisu wydania lub odbioru live.

Po domknięciu kodu 2026-10-06 foldery wirtualne wymagają świadomego włączenia
w ustawieniach aplikacji i są domyślnie wyłączone. Stara zmienna
`FILEES_CFAPI_SHELL_PREVIEW` ani zastane punkty nie włączają preferencji.
Przy odbiorze nowej alfy należy sprawdzić tę bramkę i przejście przez istniejące
punkty. Wyłączenie wymaga wcześniejszego odłączenia wszystkich punktów;
nie może po cichu usuwać placeholderów ani zastępować ich pełną WC.

## „Co nowego” na kartach pobrań (od 2026-09-29)

Każde wydanie może mieć `releases/<id>/notes.json`: krótkie zdania dla ludzi,
którzy decydują, czy pobrać. Trafiają tam nowości i poprawki, które użytkownik
zauważy, bez wewnętrznych zmian (decyzja właściciela z 2026-09-29). Każda
pozycja ma tekst po polsku i po angielsku.

- **Zapowiedź w commicie.** W komunikacie commitu jedna linia na język:
  `Co nowego [desktop]: …` i `What's new [desktop]: …`. Zakresy to `server`,
  `desktop`, `windows`, `linux` i `android`. Rodzaj można dopisać po ukośniku:
  `[server/admin]`, `[windows/fix]`, `[desktop/security]`. Zmiany wewnętrzne
  nie dostają takiej linii.
- **Szkic.** Skrypty `prepare-*-release.sh` wywołują
  `tools/release-notes-draft.sh`. Ten zbiera zapowiedzi z `svn log` od wydania,
  na które wskazuje kanał tego komponentu, i zapisuje
  `releases/<id>/notes.draft.json`. Pozycje poprzednich wydań przechodzą do
  nowego pliku razem z sekwencją wydania, które je wprowadziło. Dzięki temu
  strona beta pokazuje wszystko od poprzedniej bety, także po wyczyszczeniu
  starych katalogów przez `prune-release-history.sh`.
- **Przegląd.** Człowiek poprawia szkic, uzupełnia brakujący język, usuwa to,
  czego użytkownik nie zauważy, zapisuje wynik jako `notes.json` i sprawdza go:
  `go run ./cmd/filees-release-notes lint -release-id <id> -sequence <n> releases/<id>/notes.json`.
  `notes.draft.json` usuwa się przed commitem.
- **Podpis.** `release-sign-and-publish.sh` podpisuje `notes.json` razem
  z manifestami, w tym samym commicie. Odmawia podpisu, gdy w katalogu leży
  szkic. Awans do bety wymaga ważnego podpisu notatek, tak jak manifestów.
  To osobny podpis, więc wydanie z notatkami prosi o hasło o jeden raz więcej.
  Kanał ani manifest nie mogą nieść sumy notatek: klienci parsują je ściśle
  i odrzuciliby nieznane pole (decyzja właściciela z 2026-09-30).
- **Wydanie bez `notes.json` jest poprawne.** Jego karta nie ma listy.
- **Wyjątek: podniesiony `security_epoch`.** Takie wydanie blokuje powrót do
  wersji sprzed siebie, więc jego karta musi mówić, że aktualizacja jest ważna.
  Jego notatki muszą mieć własną pozycję `kind: security` w obu językach.
  Wystarczy ogólne zdanie („Poprawki bezpieczeństwa” / „Security fixes”), bez
  szczegółów podatności (decyzja właściciela z 2026-09-29).
  - Szkic dostaje pustą pozycję do uzupełnienia.
  - `lint` z `-security-epoch N -previous-security-epoch M` sprawdza, że pozycja
    należy do tego wydania, a nie przeszła z poprzedniego.
  - Skrypt podpisu porównuje `security_epoch` kandydata z bieżącym kanałem i przy
    wzroście odmawia wydaniu bez `notes.json` z pozycją `security`.

Limity: 20 nowych pozycji na wydanie, 60 w pliku, 160 znaków na zdanie. Tekst
nie może zawierać znaków sterujących ani znaków formatujących, w tym bidi.

## Samodzielny CLI Linux/OpenBSD

`cmd/filees-client/VERSION` określa własną wersję CLI, niezależną od desktopu.
Pierwsze wydanie ma 0.1.0. Budować z czystej, jednolitej rewizji SVN albo
jej dokładnego eksportu. `SOURCE_REVISION=rNNNN` trafia do binarium;
`filees-client version` pokazuje `0.1.0+rNNNN`. Oba archiwa mają binarium,
README i `filees-client(1)`, bez pary desktopowej i bundla serwera.

Po przeglądzie szkicu notatek (component `cli`, scope `linux`, zgodnie
z obecną konwencją opisów commitów) zapisać go jako osobny `notes.json`:

```sh
SOURCE_REVISION=rNNNN NOTES_FILE=/abs/reviewed-notes.json \
FILEES_BIN_WC=/abs/FILEES-BIN KEY_ID=release-2026-a \
sh tools/prepare-cli-release.sh
```

Kandydat `releases/rNNNN-cli/channel-cli.json` wskazuje wyłącznie
`cli/linux-amd64` i `cli/openbsd-amd64`. Przed commitem i podpisem sprawdzić
wersje, sumy, tryb 0755, `govulncheck -mode=binary` i natywny odbiór
rozpakowanego pliku na obu platformach. Test potwierdzenia GET można
uruchomić przez `FILEES_CLI_E2E_BINARY=/abs/filees-client go test
./pkg/whaleclient -run TestCLIGetReleaseReceipt`; endpoint SSH jest
syntetyczny, ale cache i rezerwacje używają rzeczywistego workera.

Po commicie do FILEES-BIN, wyłącznie na maszynie podpisującej:

```sh
RELEASE_ID=rNNNN-cli CHANNEL=cli sh tools/release-sign-and-publish.sh
```

Promotor podpisuje manifesty i notatki oraz publikuje `channels/cli.json`.
Kandydat ma `built-for-channel=cli`; nie wolno kierować go na desktop,
Android ani kanały serwera. Retencja obejmuje osobno sufiks `-cli`.
Od źródeł r2089 + zmiana z 2026-10-11 CLI ma polecenia `install`/`update`
dla Linux/amd64 i OpenBSD/amd64. Producent wymaga publicznego klucza
`FILEES_RELEASE_PUBKEY` (domyślnie `$FILEES_BIN_WC/FILEESrelease.pub`) i
wstrzykuje go razem z `KEY_ID` oraz `FILEES_RELEASE_REPO_URL` (domyślnie
`svn://cloud.atmprojekt.pl/FILEES-BIN`). Klucza prywatnego nie używa.
Sam `cmd/filees-client/build.sh` wymaga podania wszystkich trzech zmiennych
`FILEES_RELEASE_PUBKEY`, `FILEES_RELEASE_KEY_ID`, `FILEES_RELEASE_REPO_URL`
albo żadnej; developerski build bez trust root nie instaluje z sieci.

Przed podpisem sprawdzić także pierwszy install, update i `--check` z
rzeczywistym SVN na obu platformach, w tym OpenBSD pledge/unveil. Instalator
sprawdza osobny kanał, oba podpisy, platformę, ważność i sumy; zachowuje
trwały próg antyrollback przed podmianą, pojedynczy poprzedni program i
sprawdzaną paczkę w cache. Źródłowa rewizja instalatora jest dodatkowym
progiem pierwszej instalacji. Dokładne retry jest dopuszczalne.
Weryfikacja wstępnego archiwum znanym kluczem wydawcy pozostaje obowiązkiem
operatora przed wykonaniem jego programu. Paczka r2016 nie ma instalatora;
do bootstrapa potrzebne jest przyszłe podpisane wydanie z tą zmianą.
Przebieg nie zmienia profili, aktywacji ani crona. Szczegóły prefiksu i
wznowienia: `cmd/filees-client/readme-cli-client.md`, `filees-client(1)`.
