# Analiza próbek obserwatora pamięci

### Diagnostyczne rozdzielenie skanów i skrótów (Windows)

Z katalogu projektu uruchom `node tools/desktop-memory-analysis/scan-overlay.cjs`.
Zwrócony plik JSON podaj do `go test -overlay <json>` lub do diagnostycznego
`go build -overlay <json>`. Generator sprawdza unikalność punktów pomiaru,
tworzy osobny katalog w tmp i nie zmienia źródeł produktu. Bez nakładki
zwykła kompilacja nie ma ani licznika, ani dodatkowego zapisu.

W kontrolowanej próbie identyfikuj PID i hash demona. Po pierwszym mierzonym
wywołaniu stderr zawiera maksymalnie 240 pięciosekundowych rekordów
`FILEES_SCAN_WINDOW`, bez ścieżek, nazw plików, identyfikatorów WC i danych.
Zestaw je z niezależnymi licznikami procesu Windows w tych samych oknach po
gotowości kotwic. FromMS/ToMS to czas Unix w ms, czasy trwania pochodzą
z zegara monotonicznego. W tablicach kolejność: **przejście WC, przejście
partii kotwicy, odczyt do SHA-256 mapy**. Started/Finished liczą wywołania,
także przerwane; WorkNS to suma równoległych czasów ściennych, nie czas CPU.
Peak to maksymalna równoległość danej kategorii. EitherWalkNS to unia czasu
obu przejść, BothWalkNS to ich część wspólna (nie suma iloczynów par).
PassStarts/PassEnds odróżniają rozpoczęcia i ukończenia logicznych przebiegów
kotwic od setek partii; ponowienie tej samej pracy nie jest nowym początkiem.
HashedBytes oznacza bajty faktycznie przekazane do skrótu; zaliczane na końcu
wywołania, nie obejmują dekodowania JSON. Nie liczymy czasu pracy pomocników
ani odczytu pliku użytkownika jako kosztu SHA mapy. Wcześniejsze zakończenie
procesu pozostawia tylko pełne zapisane okna.

Skrypty Node do próbek z `tmp/desktop-memory-watch` (`DESKTOP_MEMORY_WATCH.md`).
Tylko czytają; wynik pośredni trzymaj poza repozytorium.

```sh
node tools/desktop-memory-analysis/collect.cjs tmp/desktop-memory-watch <plik.json>
node tools/desktop-memory-analysis/series.cjs <plik.json> 6     # trend każdej sesji ≥ 6 h
node tools/desktop-memory-analysis/webview.cjs <plik.json>      # suma WebView2 na sesję GUI
node tools/desktop-memory-analysis/shape.cjs <plik.json> <PID GUI> ...  # przebieg co 2 h

sh tools/desktop-memory-analysis/release-hashes.sh r2130 > <mapa.txt>   # hash → wydanie z FILEES-BIN
node tools/desktop-memory-analysis/builds.cjs <plik.json> <mapa.txt> 6  # porównanie wydań
```

Koszt jednej rundy obserwatora kotwicy na tej maszynie (tylko odczyt):

```sh
go run tools/desktop-memory-analysis/anchor_observer_cost.go <repository-lifecycle.json>
```

Porównaj operacje „inne” i bajty na rundę z licznikami I/O demona, żeby
policzyć, jak często demon powtarza rundę.

Rytm demona co 100 ms i koszt procesów potomnych (tylko Windows):

```sh
go run tools/desktop-memory-analysis/process_sampler.go <PID demona> 100 1500 > <plik.csv>
go run tools/desktop-memory-analysis/child_cost.go 10 <filees-svn.exe> info --url <svn+ssh://…>
```

`process_sampler` pokazuje fale (np. minutowe) i tło między nimi; procesor
w jednym wierszu ma rozdzielczość 15,6 ms, więc uśredniaj wiele wierszy.
Procesy uruchamiane przez demona (częstość, koszt, polecenie bez wartości):

```sh
go run tools/desktop-memory-analysis/child_tracker.go <PID demona> 120
```

`child_cost` liczy procesor rodzica i wszystkich potomków przez obiekt zadania
(job), także tych, które już się zakończyły. Licznik demona nie obejmuje
procesora krótkich potomków, takich jak `filees-svn` i tunel `ssh-exec`.
Tunel wymaga `SVN_SSH` i `LC_ALL=C` jak w demonie (`svnProcessEnvironment`).

`builds.cjs` grupuje sesje GUI i demona według hasha obrazu ze `starts/`.
Hash spoza mapy to build deweloperski (`dev <hash>`). Demon ma hash od
2026-11-25; starsze sesje demona są `unknown`. Każde nowe wydanie dostaje
w tabeli swój wiersz. Po kilku sesjach 6 h widać, czy tempo wycieku,
procesor albo przepływ się zmieniły.

Seria to PID i czas startu; pierwsze 30 minut pomijane; nachylenie Theila–Sena
z median godzinowych. Wyniki z 2026-11-25:
`implementation notes (not distributed)`.

### Windows: próba GUI Wails beta.6 / 3.1.0

Z korzenia FileES: `pwsh -File tools/desktop-memory-analysis/wails-ab.ps1`
(opcjonalnie `-Go <go.exe>`). Osobne pliki modułu, profil WebView2 dla
każdego uruchomienia i syntetyczne dane; bez IPC demona, usług domenowych,
instalacji ani uruchomienia drugiej produkcyjnej instancji. Testowy panel
pokazuje się na krótko. Potrzebne sesja graficzna, WebView2 i zależności Go.
Plik `.go.in` dodawany jako test wyłącznie przez overlay, nie do produktu.

Kolejność beta/stable/stable/beta, jedna aktywna instancja. Główna strona i
renderowanie z produktu, most ograniczony do Snapshot/ACK, sześć pomocniczych
okien z załadowanym runtime, bez dodatkowych usług. Fazy widoczna/ukryta
po 20 s bez emisji i przy 2 rewizjach/s. Zliczane ACK, bajty JSON widoku,
CPU procesu Go i jego potomków WebView2 oraz WriteTransferCount procesu Go
(obejmuje IPC, nie oznacza zapisu na nośniku). Zmiana składu grupy WebView2
lub brak ACK unieważnia fazę. Osobny `-OrbitControl` porównuje widoczne
okno bez emisji: trzy dekoracyjne pierścienie w ruchu/zatrzymane/w ruchu.
`-OrbitVariants 'base,jsw15,allpaused,base'` porównuje warianty pierścieni
w podanej kolejności (Wails z `go.mod`, po 20 s): `base`, `paused`,
`allpaused`, `steps20`/`steps30`, `isolated`, `isolated+steps20`, obrót
zegarem `js10`/`js20`/`js30` oraz `jsw10`/`jsw15`/`jsw20`/`jsw30` z osobną warstwą.
`-OrbitLive` otwiera okno do oceny wzrokiem: obecny CSS, zegar 20 i 15 kl./s
(klawisze 1–3), ten sam kąt przy przełączaniu, tryb na ślepo z odkryciem;
zamknięcie okna lub „Zakończ” kończy próbę, najpóźniej po 30 min.
Krótki test, nie pomiar długookresowego przyrostu pamięci.
