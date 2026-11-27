# filees-cfapi — punkt zaczepienia w Eksploratorze

Opcjonalne `connect --tree-in <hex> --tree-out <hex>` przyjmuje dwie
odziedziczone końcówki anonimowych potoków. Dopiero `tree_channel_v1`
w odpowiedzi „connected” potwierdza kanał dla danego połączenia. Osobny
wątek odczytuje liczbę 1–64 i tyle ścieżek (UTF-8, LF); zwraca jeden
wiersz JSON identyczny jak `tree-states`. Jedna partia w locie na korzeń.
Utrata odpowiedzi nie potwierdza stanu. Kanał nie obsługuje pobierania
treści, poleceń zapisu ani dowodów z wcześniejszych tur.

## Opcjonalny ślad pobrań — 2026-10-27

Aktualizacja 2026-11-04: opt-in obejmuje również etapy tree-set, otwarcia,
rezerwacji, disposition/close oraz delete/FETCH callbacków. `operation`
jest wyłącznie numeric `state-N`; nie zawiera ścieżki. Dodatkowe ramki mają
limit8192+marker na proces i ten sam bounded collector. Opcjonalne
`FILEES_CFAPI_TRACE_REPO=<repo-id>` przy starcie demona ogranicza ślad do
jednego repo; bez niego działa dotychczasowy zakres. Wyłączenie jak poniżej.

Mutacja rezerwuje FileID, ale nie utrzymuje g_fetch_lock przez Windows I/O:
delete może synchronicznie uruchomić odczyt tego samego placeholdera.
Istniejący fetch blokuje admission mutacji, nowy kolidujący fetch otrzymuje
szybkie IN_USE bez dostępu do sieci. Rezerwacja trwa do zamknięcia uchwytu;
nie rozszerza uprawnień i nie omija kontroli identity/USN/byte-free.

`FILEES_CFAPI_FETCH_TRACE=1` przy starcie zgodnego demona włącza metadane
diagnostyczne. Domyślnie OFF; nie zmienia kolejki, uprawnień, timeoutów,
integrity ani anulowania. Wariant nocfapi nie uruchamia kolektora.
Wyłączenie: usunąć flagę i uruchomić parę zwykłym torem; zapisane ślady
pozostają. Samo skasowanie logów nie jest naprawą awarii.

Helper z `fetch_timing_v1` emituje `fetch-timing<TAB>JSON` na istniejącym
stdout connect. Starszy daemon ignoruje te ramki; starszy helper nie daje
`ready`, więc nowy ślad jest wtedy niekompletny. Start bez kolektora usuwa
odziedziczoną flagę z otoczenia pomocnika. Zwykłe stdout request/ACK oraz
receipty pełnej hydratacji pozostają bez zmian.

Ramka `filees.cfapi-fetch-native/v1`: phase, id, UTC at_ms, provider_pid,
callback_tid (NIE wątek aplikacji), requester_pid, hex file_id/request_key/
transfer_key, flags, offset/length, monotoniczne elapsed_ms i HRESULT.
Fazy: ready, request, waiting (co5s aktywnego oczekiwania), daemon_answer,
transfer_begin/end, fetch_end, cancel i odmowy capacity/request_invalid.
Cancel z id0 łączy się po kluczach Windows; sygnał cancel nie twierdzi, że
materializacja została przerwana. transfer_end/S_OK znaczy przyjęcie
żądanego zakresu przez CfExecute, nie pełny plik, adopt ani commit.

Demon zapisuje `filees.cfapi-fetch-trace/v1` w owner-only katalogu
`cfapi-fetch-trace` obok katalogu profiles, POZA WC. RepoID/provider PID
wiążą sesję z punktem; root/file mają sesyjne HMAC klucze. Tylko basename
programu, bez ścieżek dokumentów, identity, argv/stderr SSH i treści.
Kontekst przenosi opaque token do native SVN: client_wait (mutex),
budget_wait (sloty), process (życie dziecka). Cache rozdziela load i wait.
answer_queued i pipe_write NIE są potwierdzeniem odbioru przez Windows.

Zapis w tle, dwa kanały po256, lost_total zamiast backpressure, flush250ms.
Maksymalnie4 pliki po2MiB; stałe sloty fetch-00…03 i exclusive create bez
nadpisywania, również przy nakładających się kolektorach. Pełna retencja,
błąd zapisu lub quota zatrzymują capture, nie synchronizację. Limit ma
marker size_limit_incomplete. Nie czyścić dawnych śladów automatycznie.
Capture_end/stopped nie dowodzi zakończenia żądań; nagły exit/brak footer,
brak native ready, unknown requester, luki/licznik lost>0 albo brak części
chunków uniemożliwiają użycie braku Search* jako dowodu jego nieobecności.
Nawet kompletny ślad FETCH_DATA nie wyklucza blokowania na metadanych.
Do ustalenia przyczyny potrzebna korelacja ze stosem indeksatora, nie sama
zbieżność czasu. Próby natywne wyłącznie na danych syntetycznych; wdrożenie
nie włącza WSearch ani nie usuwa istniejących rejestracji.

## Pierwsze pobranie i odświeżanie drzewa — 2026-10-27

`fetch_tree_exclusion_v1`: connected provider odnotowuje dokładny FileID
aktywnego FETCH_DATA przed wysłaniem pytania o treść. Chroni go przez
oczekiwanie na przypięty odczyt i przekazanie zakresu Windowsowi. Przed
zmianą/usunięciem istniejącego obiektu `tree-set`/`recovery-remove` sprawdza
ten rejestr pod krótkim lokalnym zamkiem; aktywny transfer zwraca
ERROR_BUSY (0x800700aa), bez mutacji. Inne FileID nie czekają na jego sieć.
Zamek nigdy nie jest trzymany podczas odczytu serwera. Równoległe zakresy
tego samego obiektu mają oddzielne wpisy do zakończenia każdego callbacku.

Observer zachowuje wtedy target/cursor i wraca w kolejnym zwykłym ticku,
bez relistingu, pomijania pozycji i przedwczesnego receipt. Replay SVN
klasyfikuje tę samą odmowę jako waiting. Rejestr znika po sukcesie, błędzie
lub końcu procesu dostawcy, nie jest trwałą intencją ani nowym monitorem.
Pojedyncze anulowanie żądania przez Windows nie deklaruje zakończenia
wciąż działającej materializacji; chronimy ją do rzeczywistego powrotu.

Powód: odświeżanie zmieniało legacy seed identity na wersjonowaną albo
rewizję7 na8 podczas oczekiwania na bajty7. Integrity słusznie odmawiało
niezgodnego obiektu. Naprawa usuwa kolizję, nie akceptuje różnej identity,
FileID, USN ani błędnego hasha i nie ponawia automatycznie nieudanego fetch.
Nowy demon wymaga zgodnego helpera przed podłączeniem; starsza para nie
wdraża tej ochrony. Testy wyłącznie na izolowanych punktach.

## Zachowanie pobranych zakresów przy replay — 2026-10-27

`workqueue_projection_retain_v1` dodaje prywatne `recovery-retain` z tymi
samymi polami co `recovery-remove`: id, rel, identity, size, FileID, USN.
Wyłącznie rzeczywisty callback SVN wybiera ten tor dla czystego zdalnego
placeholdera z pobranymi zakresami. Helper sprawdza własny punkt, tożsamość,
rozmiar, USN i pojedynczy link pod uchwytem wykluczającym zapis. Nie usuwa
obiektu, nie zmienia tożsamości, nie czyta ani nie pobiera treści. Zachowuje
również częściową hydratację. ACK pozwala SVN rozliczyć własną pracę
administracyjną, nie jest potwierdzeniem publikacji lub usunięcia w repo.

To istotne, kiedy SVN usunął już BASE z NODES: czysta flaga nie dowodzi
zgodności bajtów z dawnym pristine. Nie zgadujemy checksum i nie odrzucamy
danych. Brudny, obcy lub zastąpiony obiekt nadal zatrzymuje replay.
Lokalny filees.local/v1 ma osobne recovery-retain-local i cechę
workqueue_projection_local_retain_v1. Tylko pełny clean obiekt, dokładne
FileID/USN/size/single-link pod wyłącznym uchwytem; operacja niczego nie
usuwa, nie czyta i nie zmienia identity. Demon wymaga verified provenance
oraz po replay uzgadnia bajty z aktualnym BASE pod recovery fence, zanim
pozwoli skanerowi publikować. Ta cecha nie rozszerza zwykłego remote retain.
Zwykłe `recovery-remove` nadal wymaga OnDisk=0. Dokładny `tree-set` no-op
potwierdza ten sam zachowany obiekt, lecz jakakolwiek zmiana identity,
rozmiaru lub usunięcie nadal wymaga bezbajtowego placeholdera.

Listing HEAD i odtworzenie bazy seed nie trzymają globalnego intent ani
uchwytów blokujących przeniesienie korzenia. Przed zapisem lub partią
projekcji demon ponawia admission i kontrolę lifecycle, FileID korzenia,
trwałych blokad oraz dokładnej generacji manifestu. Spóźniony wynik nie
nadpisuje nowego przypięcia/manifestu. Pod writerem callback nadal nigdy
nie czeka na globalny intent; busy oznacza odroczenie, nie zgodę zastępczą.
Wymaga nowego demona i helpera; testy izolowane nie są odbiorem żywej pary.

## Wewnętrzne usuwanie z kolejki SVN — 2026-10-21

`workqueue_projection_bound_v1` dotyczy wyłącznie prywatnego kanału
połączonego dostawcy. `recovery-remove` wiąże ścieżkę z FileID/USN,
tożsamością, rozmiarem i aktualnym punktem. Przyjmuje tylko czysty plik
zdalny bez bajtów lokalnych/zmienionych. Uchwyt wyklucza zapisy przez
FILE_APPEND_DATA, nie czyta ani nie dopisuje danych; pozostaje otwarty
do usunięcia dokładnego obiektu. Własne dopuszczenie delete zachowuje
dotychczasowe związanie z PID dostawcy i konkretnym obiektem.

To nie nowa intencja usunięcia w repozytorium ani komenda menu/CLI.
Wywołanie pochodzi z rzeczywistego zadania SVN pod writerem. Go utrwala
wskazówkę ponownej projekcji przed efektem, a SVN sam potwierdza swoją
kolejkę. W tym torze usuwania lokalne bajty, zamiana obiektu, USN lub utrata
połączenia dają odmowę; nie ma rekursywnego kasowania, hydratacji ani fallbacku unlink.
Szkielet katalogów pozostaje w gestii dostawcy. Przed zdjęciem trwałej
blokady naprawy przywracany jest przypięty widok wirtualny; późniejszy
obserwator HEAD nie może zgubić nowszej wskazówki ani ukryć usunięcia
ścieżki na serwerze. Publiczne akcje delete nadal używają osobnej transakcji.

## Zakończenie zakresu a pełny plik — 2026-10-20

`fetch_range_receipt_v1`: po udanym TRANSFER_DATA helper emituje
`fetched<TAB>id<TAB>identity` dla KAŻDEGO zakresu, niezależnie od EOF.
To kandydat do przyjęcia, nie deklaracja pełnej hydratacji. Demon sprawdza
świeże metadane własnego punktu przez jednoelementowe file-states:
dokładna identity/size, pełne OnDiskDataSize i brak Partial. Przed SVN
ponawia kontrolę dostępności pod strażnikiem WC. Same bajty końcówki PDF
nie wystarczają; ostatnia dziura może nie sięgać EOF. Stare hydrated jest
obsługiwane przez tę samą niezależną kontrolę. Starszy demon ignoruje
nowe fetched, więc nie wykona przedwczesnego adopt; pełny odbiór wymaga
nowej pary daemon/helper. Most stale drenuje stdout podczas kontroli.
Zakresy jednego identity/revision/size współdzielą prywatną materializację
ograniczoną do połączenia (64 wpisy, 512 MiB z jednym większym plikiem,
15 min, Windows deny-write/delete). Cache nie zastępuje guardów/uprawnień.

## Ograniczona diagnostyka rejestracji

2026-10-16: `registration_evidence_v1` dodaje opcjonalny JSON stderr przed/po
native i Shell register/unregister oraz odczytowe `registration-snapshot`
z `--phase move_before|move_after|rollback`. Manager włącza
`FILEES_REGISTRATION_TRACE=sample|anomaly|mutation` i hex
`FILEES_REGISTRATION_OPERATION` tylko dla znanych korzeni lifecycle.
Zwykły CLI nie zapisuje niczego; stdout zachowuje dotychczasowy protokół.

Sample przechwytuje pierwsze info; anomaly pełne klasy tylko przy odmowie
lub innym dostawcy. Before/after obejmuje rzeczywiste wywołanie API, bez
automatycznej naprawy. Surowe bufory po 4096 B z returned/HRESULT, metadane
korzenia, stan Shell i wersje systemu; bez treści dzieci. Prywatny bounded
dziennik utrzymuje demon poza WC, nie helper. Opis granic i testy:
`implementation notes (not distributed)`.

## Widoczność skrótu osobno dla lokalnej WC

2026-10-12, baza r2098 + WC: shell_visibility_v1 rozdziela integrację CFAPI
od przypięcia do panelu nawigacji. shell-register przyjmuje --visible 0|1,
bez argumentu domyślnie 0. shell-visibility --root <własny punkt> --visible
0|1 zmienia prezentację HKCU; sprawdza rzeczywisty własny root,
namespace powiązany z bieżącym SID/ścieżką, TargetFolderPath i nazwę FileES.
Nie wyrejestrowuje SDK ani CFAPI i nie zmienia danych. Natywne przełączenie
0/1 z zachowaniem sąsiada i bajtów PASS, wizualny Explorer osobno.

2026-10-13: samo pin=0 nie ukrywa wpisu przy „Pokaż wszystkie foldery”.
`shell_namespace_visibility_v1` usuwa przy ukryciu tylko odwołanie HKCU
Desktop/NameSpace/CLSID, ustawia SFGAO_NONENUMERATED w klasie skrótu
(pozostałe flagi zachowane), a przy pokazaniu odtwarza odwołanie z tym
samym ID i zdejmuje tę flagę. Klasa CLSID i SyncRootManager pozostają.
Odwołanie musi mieć wyłącznie domyślną wartość dokładnego ID, bez dzieci;
obce wartości/podklucze odmawiają przed zmianą. Powiadomienie dokładnego
namespace odświeża otwarte drzewa, bez restartu powłoki (od 2026-10-21
bez wcześniejszego globalnego odświeżania pulpitu i ikon).
Przy ukrywaniu pomocnik wyszukuje także dodatkowe liście Desktop/NameSpace
z dokładnym ID, które poprzednie Register pozostawiło poza bieżącym
NamespaceCLSID. Odczyt ograniczony do 512 liści; każda klasa ponownie
sprawdzana względem ścieżki i etykiety FileES. „Pokaż” odtwarza tylko
bieżący skrót, nie martwe duplikaty.

2026-10-21, próba ograniczenia migotania rozruchowego: widoczność zapisuje
DWORD-y tylko przy różnicy; identyczne show/hide jest bez zapisu i bez
powiadomień. PIDL konkretnego namespace zostaje odczytany przed usunięciem
jego liścia; tylko rzeczywista zmiana wysyła MKDIR/RMDIR tego PIDL. Usunięto
ASSOCCHANGED i UPDATEDIR pulpitu, także ze sprzątania obsolete. Unregister
nadal powiadamia o własnej ścieżce. Bez zmian rejestracji CFAPI, policies,
identyfikacji właściciela, FIFO i drain.

Pełne SDK Register celowo pozostaje: w izolowanej próbie na tym Windows
GetCurrentSyncRoots i GetSyncRootInformationForFolder pomijały ukryty punkt
mimo poprawnego zapisu SyncRootManager. Wstępny wariant pomijania zgodnego
Register nie przeszedł testu i został wycofany, nie zastąpiony zaufaniem do
cache lub samej nazwy. Nie deklarujemy więc cichego SDK ani całkowitego
braku migotania przed odbiorem wizualnym na żywej parze.

Niepakowany `FILEES_CFAPI_BUILD_SHELL_NOTIFY_PROBE=ON` buduje dodatkowy
`filees-cfapi-shell-notify-probe.exe`, który zamiast naszych wywołań
SHChangeNotify emituje ograniczone rekordy event/flags/targeted na stderr.
Nie przechwytuje efektów wewnętrznych Windows SDK. Test
TestShellNotificationsQuietVisibilityAndTargetedRegistration wymaga tego
obrazu w FILEES_CFAPI_SHELL_NOTIFY_PROBE, sprawdza brak globalnych/desktop
powiadomień, cztery ponowienia show/hide bez zapisu (czasy kluczy i CLSID),
osiem Register, zmianę ikony, odmowę zwykłego folderu i brak hydratacji.
Domyślny build i paczka nadal zawierają wyłącznie rzeczywisty helper.
Wyniki i granice: implementation notes (not distributed)

Demon zapisuje lokalną preferencję w lifecycle konkretnej WC, domyślnie
false także dla starych rekordów bez pola. Odtwarza ją przy rejestracji
punktu, po move/restart. Zapis odbywa się przed efektem Shell; utrata
odpowiedzi/odmowa nie cofa preferencji i nie potwierdza widoczności.
GUI używa istniejących ustawień folderu i osobnego potwierdzenia pokaż/
ukryj; nie jest to ustawienie globalne ani serwera. Opcjonalna capability
wymaga nowego pomocnika; stary helper nie dostaje nowego ustawienia GUI.

## Ukrywanie nieaktualnych skrótów Explorera

2026-10-12, baza r2096 + WC: opcjonalne `shell_hide_obsolete_v1` dodaje
`shell-hide-obsolete --root <stara ścieżka> --registration-id <ID>`.
To wyłącznie zmiana widoczności istniejącego skrótu: DWORD
`System.IsPinnedToNameSpaceTree=0`, SFGAO_NONENUMERATED w dokładnej klasie
HKCU, usunięcie związanego odwołania Desktop/NameSpace i powiadomienie
Shell. Rejestracja SDK/CFAPI oraz pliki pozostają. Nie używać Unregister
do sprzątania brakującej starej ścieżki: Windows może nadal śledzić
przeniesiony działający punkt po FileID, co wykazała próba natywna.

Pomocnik niezależnie wiąże ID z bieżącym SID i SHA-256 ścieżki, odczytuje
SyncRootManager/UserSyncRoots oraz NamespaceCLSID, sprawdza TargetFolderPath
i nazwę FileES w istniejącej klasie. Wymaga brakującej ścieżki na dostępnym
lokalnym stałym woluminie; istniejący/nieznany/odłączony cel odmawia.
Nie usuwa klasy CLSID ani rejestracji dostawcy. Go chroni wszystkie ścieżki lifecycle,
w tym pending/preserved, i wykonuje bounded sweep pod istniejącą blokadą
raz przy starcie lub zmianie zestawu ścieżek. Stary helper jest pomijany.
Warianty Linux/nocfapi bez nowych efektów. Native fixtures i regresje PASS;
żywy Explorer i dystrybucja nadal osobno. Brak globalnego przełącznika GUI.

## Zweryfikowane przygotowanie zwolnienia — 2026-10-10, baza r2071 + WC

Produkcja wymaga `prepare_release_verified_v1`, bez fallbacku do starszego
helpera. Prywatna linia `prepare-release-verified` ma kolejno ID żądania,
ścieżkę, zachowany USN, `volume:index`, rozmiar i SHA-256 (64 małe znaki hex),
oddzielone TAB. Odpowiedź nadal `release-prepared` z dokładnym ID/HRESULT.
Journal v2 zachowuje pierwotny token; późniejszy USN jest dopuszczalny tylko
dla tego samego pełnego, czystego, lokalnego FileES. Pomocnik pod uchwytem
bez współdzielenia sam sprawdza FileID, rozmiar i wszystkie bajty względem
trwałej kopii, a następnie ponownie kontroluje stan CFAPI przed revert.
Hash strumieniowy SHA-256 korzysta z systemowego BCrypt, bufor 64 KiB.
Zmiana bajtów/obiektu, brudny stan, czytelnik/pisarz lub błędny dowód
odmawiają bez revert. Nie jest to zgoda na ponawianie niepewnych efektów:
po prepare_requested działa dotychczasowe recovery, bez drugiego prepare.
Legacy `prepare-release` i `prepare-release-bound` nadal wymagają dokładnego
USN. Natywne SVN nadal niezależnie weryfikuje kopię/BASE przed wykluczeniem.
Zgodność starszych rekordów i fence pozostaje; stary program nie dostaje
automatycznego zaufania do nowego pomocnika. Odbiór live osobno od fixture.

## Metadane odtworzonego wpisu 2026-10-06

Opcjonalne release_observation_v1 rozszerza odpowiedź pojedynczego
file-state o size i identity. To rozmiar logiczny oraz ograniczona,
poprawna tożsamość UTF-16 przekonwertowana do UTF-8; brak obsługiwanej
tożsamości zwraca pusty tekst, nie zgodę. Nadal wyłącznie metadane
własnego korzenia, bez odczytu bajtów i sieci. Stan i flaga chmurki same
nie potwierdzają tożsamości pobrania. Odpowiedź zbiorcza pozostaje bez zmian.

Prywatne recoverSeed w Go używa tego odczytu po faktycznym wykluczeniu
z SVN, porównując rejestr v2 z UUID repo oraz zabezpieczone bajty.
Odtwarza jedynie brakujący wpis przez podłączony restore-release;
zastane obiekty nie są zastępowane. Nie wywołuje prepare/exclude ani
nie usuwa kopii. Nie jest podpięte do menedżera/startup/GUI; pierwsza
część transakcji i ochrona podmiany nazwy między procesami pozostają.
Dowody: implementation notes (not distributed)

## Wewnętrzne przygotowanie i odtworzenie po wykluczeniu 2026-10-06

Podłączony pomocnik rozumie dwie opcjonalne linie prywatnego mostu:

```
demon  -> helper   prepare-release <TAB> id <TAB> ścieżka <TAB> USN
helper -> demon    release-prepared <TAB> id <TAB> HRESULT
demon  -> helper   restore-release <TAB> id <TAB> ścieżka <TAB> rozmiar
helper -> demon    release-restored <TAB> id <TAB> HRESULT
```

`prepare_release_usn_v1` oznacza kontrolę własnego pełnego lokalnego
pliku, markera, stanu bez zmian i USN pod uchwytem READ/WRITE_DAC bez
współdzielenia. Otwarci czytelnicy/pisarze, niepełny plik, nieaktualny token
i prywatna/obca ścieżka odmawiają. Revert usuwa tylko oznaczenia CFAPI,
nie bajty; atrybut tylko do odczytu pozostaje. Kontrolka bez zmian nie
zastępuje porównania z bazową treścią SVN i zabezpieczenia poza WC.

`restore_release_v1` tworzy dokładnie jeden nowy niepobrany wpis. Tożsamością
pobrania jest ścieżka w repo, a rozmiar pochodzi od przyszłego koordynatora.
Istniejący plik, placeholder lub katalog odmawiają bez zastępowania.
Faktyczny korzeń rodzica jest sprawdzany przez uchwyt, również przy junction.
Zadanie trafia do podłączonego pomocnika: odtworzenie przez osobny proces
przy aktywnym dostawcy odmawiało z CLOUD_FILE_IN_USE.

Nie ma samodzielnych czasowników, wywołania z demona ani nowej akcji GUI.
Trwała transakcja, blokada WC między etapami, kontrola zmiany nazwy/podmiany,
odzyskanie po przerwaniu i wycofanie kopii zabezpieczającej są nadal konieczne.
Uchwyty nie stanowią rezerwacji ścieżki po odpowiedzi pomocnika.
Dowody: `implementation notes (not distributed)`.

## Świadome pobranie jednego pliku 2026-10-06

`hydrate --root <punkt> --rel <plik>` sprawdza własny punkt i faktyczny
korzeń otwartego pliku przed żądaniem bajtów. Otwiera metadane z WRITE_DAC,
bez READ_DATA, potem CfHydratePlaceholder żąda całości przez działającego
dostawcę. Odmawia folderów, prywatnych ścieżek i wyjścia poza punkt.
Nie przypina na stałe, nie nadaje stanu czystego, nie konwertuje ani nie wywołuje SVN;
plik już lokalny pozostaje bez zmian, również przy nieopublikowanej edycji.
Funkcja wymaga flagi zgodności explicit_hydrate_v1.

Przeglądarka demona używa istniejącego repo.head_materialize. Powodzenie
hydratacji nie wystarcza: demon czeka na status potwierdzający przyjęcie
ścieżki do WC. Status używa strażnika pisarza, ale samo oczekiwanie na
hydratację nie trzyma go, bo callback adopt też go potrzebuje. Brak zgodnego
helpera nie pozwala użyć zwykłego SVN na placeholderach. Folderowe pobranie,
zwolnienie miejsca i wybór przy masowych pobraniach są osobnymi porcjami.
Raport: `implementation notes (not distributed)`.

## Bieżąca próba stanów — 2026-10-05, baza r1921 + WC

Oznaczenia systemowe nadal wymagają `FILEES_CFAPI_SHELL_PREVIEW=1`;
nie są domyślnie włączone. W tym trybie po przyjęciu przez SVN plik
zachowuje CFAPI i wszystkie lokalne bajty (`ALWAYS_FULL`, bez zwalniania
miejsca). Tożsamość `filees.local/v1` odróżnia tę lokalną pracę od
niewczytanego wpisu drzewa. Zmiana nazwy i usunięcie lokalnego pliku
przechodzą do zwykłego obserwatora/publikacji; niewczytane wpisy nadal
odmawiają. Bez zmiennej działa dotychczasowy tor `adopt` → `revert`.

`file-state --root <punkt> --rel <plik>` odczytuje wyłącznie metadane:
placeholder, dostępność bajtów, stan lokalny/bez zmian i token USN.
Nie pobiera danych. Prywatny most podłączonego dostawcy otrzymuje:

```
demon  -> helper   state-set <TAB> id <TAB> ścieżka względna <TAB> USN <TAB> 0|1
helper -> demon    state-set <TAB> id <TAB> HRESULT
```

Nie ma samodzielnego polecenia do ustawiania stanu. Helper sprawdza własny
korzeń, faktyczny identyfikator punktu otwartego pliku, lokalne bajty i USN.
Krótki wyłączny uchwyt chroni porównanie i zapis metadanych; nie zdejmuje
atrybutu tylko do odczytu. Niepełny plik i nieaktualny token odmawiają.
Flaga zgodności `local_state_usn_v1` oznacza, że nowy demon wymaga nowego
helpera w tej samej paczce, również gdy próba jest wyłączona.

Demon sprawdza status SVN przed potwierdzeniem braku zmian, w tym stan
właściwości. Brak wiersza lub błąd nie oznacza pliku czystego. Odczyt
jeden raz obejmuje najwyżej 64 lokalne ścieżki, również przy błędach;
kursor i odpowiedzi nie tworzą trwałej pamięci wszystkich ścieżek.
Nadal potrzebne przed domyślnym użyciem: zbiorczy odczyt zamiast procesów
per plik, serializacja statusu/właściwości z pisarzem WC i odbiór wyglądu
powłoki. USN zabezpiecza bajty, nie zmiany właściwości w bazie SVN.
Na woluminie bez obsługi wymaganego USN potwierdzenie nie jest nadawane.

Testy na syntetycznych punktach: pełne pobranie/adopt, edycja/publikacja,
właściwości, ponowne podłączenie, zastąpienie przy zapisie, zmiana nazwy
przez usługę publikacji, tylko do odczytu i odłączenie PASS. Nie jest to
odbiór żywego BricsCAD, podglądów ani zainstalowanej pary właściciela.
Raport: `implementation notes (not distributed)`.
Datowane opisy pierwszego cięcia poniżej zachowują dawny kontrakt.

Helper powłoki Windows dla pionu „Kotwica w Eksploratorze”
(`implementation notes (not distributed)`, porcje w
`implementation notes (not distributed)`).

Podział jak przy `native/filees-svn`: **demon zna Subversion, helper zna
powłokę**. Ten program nie łączy się z żadnym serwerem i nie dotyka kopii
roboczej. Wszystko, co wie, dostaje w argumentach i na wejściu.

Wymaga Windows 10 1709+ (Cloud Files API, `cldflt.sys`). Na innych systemach
CMake odmawia konfiguracji — to nie jest przenośny kod.
Opcjonalna rejestracja powłoki używa także `ProviderId` z Windows 10 1809+.
Budowa wymaga C++17 oraz nagłówków C++/WinRT z Windows SDK. Pozostały helper
pozostaje w C; adapter nie dodaje zewnętrznych bibliotek wykonawczych.

## Czasowniki

Każdy wypisuje **jeden obiekt JSON** na standardowe wyjście
(`"schema":"filees.cfapi/v1"`), a kod wyjścia tylko go potwierdza.

| Czasownik | Co robi |
|---|---|
| `version` | wersja produktu z pliku VERSION, schemat, lista czasowników i flagi funkcji |
| `register --root <folder> --identity <tekst>` | rejestruje folder jako kotwicę; tożsamość wraca w callbackach |
| `shell-register --root <folder> --identity <tekst> --icon <plik.ico>` | rejestruje istniejący punkt FileES w powłoce użytkownika; tryb testowy |
| `unregister --root <folder>` | zdejmuje rejestrację CFAPI i powłoki, również przy ponowieniu |
| `info --root <folder>` | czy to kotwica, czyja i czy dostawca działa |
| `file-state --root <folder> --rel <plik>` | odczyt metadanych i USN, bez pobrania |
| `hydrate --root <folder> --rel <plik>` | jawne pobranie jednego pliku przez działającego dostawcę, bez zastępowania lokalnych bajtów |
| `placeholders --root <folder> [--rel <podkatalog>]` | tworzy placeholdery z listingu na wejściu |
| `connect --root <folder>` | podłącza dostawcę i **trzyma połączenie do zamknięcia wejścia** |
| `revert --root <plik>` | zamienia pobrany placeholder w zwykły plik; tylko przy niepodłączonym dostawcy |

Listing dla `placeholders` to jedna pozycja w wierszu, pola rozdzielone
tabulatorem:

```
kind <TAB> rozmiar <TAB> tożsamość <TAB> nazwa
```

`kind` to `f` albo `d`, rozmiar jest dziesiętny, nazwa idzie na końcu, bo
jako jedyna może zawierać spacje. Nazwa ze znakiem ścieżki, `..` albo
tabulatorem jest odrzucana, nie naprawiana.

## Zgodność przy uruchomieniu — 2026-09-29

Demon odpytuje `version` przed podłączeniem menedżera punktów zaczepienia.
Wymaga zgodnego schematu, wszystkich używanych funkcji oraz tej samej bazowej
wersji produktu (np. `0.1.18`). Rewizja SVN `r` nie jest porównywana; to nie
kontrola podpisu ani dowód zgodności dowolnych zmian implementacji. Zmiana
protokołu musi mieć odzwierciedlenie w schemacie lub flagach funkcji.

`FILEES_CFAPI` zmienia ścieżkę, ale nie omija kontroli. Demon z wersją `dev`
pomija tylko równość wersji produktu. Brak wersji w starym pomocniku jest
odmową także dla `dev`. Limit odpowiedzi to 64 KiB, zapytania 10 sekund
(z dodatkowym ograniczeniem oczekiwania na zamknięcie potoków).

Po odmowie nie powstaje menedżer ani możliwość tworzenia nowych punktów.
Istniejące rejestracje i foldery pozostają nietknięte; odłączenie wymagające
pomocnika jest blokowane przed sprzątaniem metadanych. Pobieranie na żądanie
pozostaje niedostępne do dostarczenia zgodnej pary. Dlatego nowy demon alfy
musi być wydany razem z nowym pomocnikiem, nie samodzielnie. Nie zmienia to
trybu częściowego podłączenia: Windows CFAPI nie przechodzi awaryjnie na sparse.

## Most do demona

`connect` rozmawia z demonem **własnym wejściem i wyjściem**, jedną linią w
każdą stronę. Helper nie zna IPC, JSON-a ani Subversion:

```
helper -> demon    fetch <TAB> id <TAB> offset <TAB> length <TAB> tożsamość
demon  -> helper   ok    <TAB> id <TAB> bezwzględna ścieżka
                   err   <TAB> id <TAB> powód
```

Tożsamość to ta sama, z którą powstał placeholder — ścieżka w repozytorium.
Demon zamienia ją na ścieżkę na dysku (materializacja niepełnej kopii), a
helper czyta stamtąd bajty i oddaje je Windowsowi kawałkami po 1 MiB.

Demon może też poprosić podłączony helper o zamianę pobranego placeholdera w
zwykły plik, gdy SVN przyjął go już do kopii roboczej:

```
demon  -> helper   revert   <TAB> id <TAB> bezwzględna ścieżka
helper -> demon    reverted <TAB> id <TAB> HRESULT
```

Musi to robić **podłączony** proces: osobne `filees-cfapi revert` przy
podłączonym dostawcy dostaje `ERROR_CLOUD_FILE_IN_USE`. `0x80070178`
(`ERROR_NOT_A_CLOUD_FILE`) w odpowiedzi znaczy, że plik już jest zwykły.

**Kto uruchamia `connect`, musi czytać jego wyjście.** Callbacki chodzą na
wielu wątkach; jeśli nikt nie odbiera linii, zapis się blokuje, callback nie
odpowiada, a każda operacja w Eksploratorze czeka **dwie minuty** na timeout
filtra. Zmierzone: z odbieranym wyjściem odmowa kasowania trwa 1,5 ms, bez
niego 4 minuty.

## Co pierwsze cięcie robi, a czego nie

### Oznaczenia powłoki — próba z 2026-09-28

`shell_root.cpp` rejestruje każdy rzeczywisty korzeń osobno przez
`StorageProviderSyncRootManager`. ID to `FileES!SID!SHA256(ścieżka)`, nie nazwa
serwera ani repozytorium. Rejestracja jest trwała, jej ponowienie nie tworzy
duplikatu. Polecenie odrzuca zwykły folder i podfolder innego punktu.
Odłączenie usuwa również wpis powłoki po wcześniejszym wyrejestrowaniu CFAPI.
Nie porównuje wtedy dawnego GUID dostawcy: Windows może już go nie zwracać.

Demon wywołuje ten krok **wyłącznie z `FILEES_CFAPI_SHELL_PREVIEW=1`**.
Bez tej zmiennej zachowuje dotychczasowy wygląd. Odbiór w Eksploratorze
potwierdził chmurki i kolumnę „Stan”, ale zwykłe lokalne pliki dostają stan
„oczekiwanie na synchronizację”. Dotyczy to też docelowo plików przyjętych
przez SVN i zamienionych w zwykłe pliki przez `revert`; nie jest to dowód
oczekującego commitu. Dlatego nie włączamy oznaczeń automatycznie w wydaniu.
Wyłączenie zmiennej nie usuwa już utworzonego wpisu — test kończy się
wyrejestrowaniem własnego punktu. Nie używać tej próby na roboczych punktach.

Menu przypinania i zwalniania miejsca jest wyłączone (`AllowPinning=false`).
Nie ma własnego rozszerzenia nakładek. Aktualny próbny kontrakt po adopt
opisano na początku dokumentu; `revert` pozostaje domyślną ścieżką.
Raport: `implementation notes (not distributed)`.

### Dostarczanie plików

Stan 2026-10-09, baza r2050 + WC: normalny helper ma `file_delete_bound_v1`.
Pojedynczy niepobrany plik może zostać usunięty po typowanym przygotowaniu
demona i exact OS completion, z trwałym dowodem, jednym remote commitem,
metadata-only uzgodnieniem SVN, manifestem/skanerem i retirement. Zwykła
odmowa pozostaje przy braku dowodów/praw, katalogu, excluded SVN node
i remote rename (w tym przeniesieniu do Kosza). Switch zgody próby nigdy
nie działa w normalnym helperze. To nie odblokowuje wszystkich kasowań
ani dowolnego przeciągania w Explorerze; starszy opis poniżej dotyczy
pierwszego cięcia. E2E/granice: `implementation notes (not distributed)`.

- Placeholder wygląda w Eksploratorze jak zwykły plik swojego typu, ma
  prawdziwą nazwę i rozmiar z HEAD, a **na dysku zajmuje zero bajtów**
  (atrybut `FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS`).
- **Kasowanie i zmiana nazwy są odmawiane.** Obie znaczyłyby zmianę
  w repozytorium, a taka decyzja należy do FileES, nie do przeciągnięcia
  myszą w Eksploratorze.
- **Otwarcie pliku działa**: `FETCH_DATA` pyta demona o ścieżkę, pokazuje
  postęp w trakcie czekania i oddaje bajty z kopii roboczej. Odmowa demona
  kończy otwarcie błędem, nigdy pustym plikiem — dla CAD-a pusty plik jest
  gorszy niż brak pliku.

## Dwie pułapki, obie kosztowały czas

1. **Katalog jako placeholder** wymaga flagi
   `CF_PLACEHOLDER_CREATE_FLAG_DISABLE_ON_DEMAND_POPULATION`. Bez niej filtr
   odmawia (`ERROR_CLOUD_FILE_NOT_SUPPORTED`), bo spodziewa się, że dostawca
   dośle zawartość na żądanie — czego to cięcie świadomie nie robi.
2. **Samo `CfConnectSyncRoot` nie wystarczy.** Dopóki dostawca nie ogłosi
   stanu przez `CfUpdateSyncProviderStatus`, system odmawia operacji
   (`ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING`) i **nie woła żadnego
   callbacku** — objaw wygląda dokładnie jak zepsuta tablica callbacków,
   czyli prowadzi w złe miejsce.

`FILEES_CFAPI_TRACE=1` wypisuje na stderr, który callback przyszedł i co
odpowiedział. Bez tej zmiennej stderr milczy, bo czyta go demon.

## Budowanie i testy

Od 2026-10-20: adapter Shell zwalnia C++/WinRT factory cache przed
`uninit_apartment`, także przy zagnieżdżonych odczytach diagnostycznych.
`info` odmawia uszkodzonej nazwy dostawcy jako `sync_root_boundary`
(0x80070166); nie daje to zgody na automatyczne przejęcie/rejestrację.
Opcja CMake `FILEES_CFAPI_BUILD_APARTMENT_PROBE=ON` dodaje wyłącznie
laboratoryjny `filees-cfapi-apartment-probe.exe`. Do testów ustaw także
`FILEES_CFAPI_APARTMENT_PROBE` na ten obraz. Wymusza zwalnianie DLL między
odczytami Shell i tworzy syntetyczną błędną rejestrację we własnym fixture;
cleanup sprawdza sentinel. Nie jest częścią MSI/bundla ani poleceniem
produkcyjnego pomocnika.

Od 2026-10-20: `download_integrity_v1`, wymagane przez nowy demon.
`file-states` podaje fizyczny `file_id` (volume serial + file index).
`verify-download --root … --rel … --identity … --file-id … --size …
--usn … --sha256 …` odczytuje wyłącznie pełny remote placeholder pod
wyłącznym uchwytem, bez recall i bez zmiany bajtów/metadanych. Sprawdza
tożsamość korzenia, pliku, rewizji, rozmiaru i USN oraz SHA-256 przypiętej
referencji. Nie jest to dowód poprawności każdej wcześniejszej odpowiedzi
TRANSFER_DATA ani walidacja zakresów przed udostępnieniem edytorowi.
Demon zapisuje pending przed podaniem materiału, verified po read-back,
held przy odmowie; bez nadpisania lokalnych edycji. Ten początkowy dowód
nie służy do porównywania późniejszych legalnych zapisów ze starą bazą.

Od 2026-10-06, baza r1953: odpowiedź `file-states` zawiera również
rozmiar i tożsamość każdego pliku. Cecha `batch_release_observation_v1`
jest wymagana przez aktualny demon; starszy pomocnik odmawia przed użyciem.
Podgląd folderu pozostaje odczytem metadanych. Jawna zgoda na pobranie
wiąże pojedynczą ścieżkę z przypiętą rewizją i faktycznym obrazem pomocnika
widzianym przez Windows; nie wyłącza strażnika innych programów.
Pobranie i zwolnienie folderu są szeregiem chronionych operacji plikowych,
nie atomową operacją ani automatyczną dehydratacją. Klasyczne menu i trwały
opt-in pozostają odrębne od tego kroku.

```powershell
cmake -S native/filees-cfapi -B <build> -G "Visual Studio 17 2022" -A x64
cmake --build <build> --config RelWithDebInfo
```

```sh
FILEES_CFAPI=<build>/RelWithDebInfo/filees-cfapi.exe \
  go test -tags native_cfapi_probe ./native/filees-cfapi/
```

Zestaw jest opt-in, bo **rejestruje prawdziwą kotwicę** w katalogu
tymczasowym. Każdy test ją po sobie wyrejestrowuje: rejestracja przeżywa
proces, testy i restart maszyny.
