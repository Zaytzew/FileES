# Analiza próbek obserwatora pamięci

Skrypty Node do próbek z `tmp/desktop-memory-watch` (`DESKTOP_MEMORY_WATCH.md`).
Tylko czytają; wynik pośredni trzymaj poza repozytorium.

```sh
node tools/desktop-memory-analysis/collect.cjs tmp/desktop-memory-watch <plik.json>
node tools/desktop-memory-analysis/series.cjs <plik.json> 6     # trend każdej sesji ≥ 6 h
node tools/desktop-memory-analysis/webview.cjs <plik.json>      # suma WebView2 na sesję GUI
node tools/desktop-memory-analysis/shape.cjs <plik.json> <PID GUI> ...  # przebieg co 2 h
```

Seria to PID i czas startu; pierwsze 30 minut pomijane; nachylenie Theila–Sena
z median godzinowych. Wyniki z 2026-11-25:
`implementation notes (not distributed)`.
