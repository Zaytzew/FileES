# Analiza próbek obserwatora pamięci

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
