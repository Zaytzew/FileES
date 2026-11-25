# Ciągły zewnętrzny obserwator pamięci desktopu

`desktop-memory-watch.ps1` zbiera po jednej próbce co 2 minuty w sesji
bieżącego użytkownika. Harmonogram Windows uruchamia `wscript.exe`, który
wywołuje PowerShell z ukrytym oknem. Nie powstaje widoczne okno konsoli przy
każdej próbce. Obserwator nie jest częścią demona ani GUI i nie wykonuje IPC,
GC, restartu ani aktualizacji FileES.

Z już otwartego PowerShell, w katalogu projektu:

```powershell
./tools/desktop-memory-watch.ps1 -Action Install
./tools/desktop-memory-watch.ps1 -Action Status
```

`Install` zakłada tylko zadanie bieżącego użytkownika `FileES Desktop Memory
Watch` i uruchamia pierwszą próbkę. Zadanie ma najmniejsze uprawnienia, działa
tylko po zalogowaniu i ponawia próbkę co 2 minuty przez 10 lat. Po uśpieniu,
wylogowaniu lub wyłączeniu komputera niewykonane terminy są lukami, a nie
zerami; przy następnym zalogowaniu zadanie znów działa. Nie zakładaj drugiego
zadania o tej samej nazwie. Zadanie wskazuje na skrypty w tej kopii roboczej;
jej przeniesienie wymaga ponownej konfiguracji.

Próbki v2 trafiają do `tmp/desktop-memory-watch/samples/YYYY-MM-DD/` według
daty UTC. Każde nowo zaobserwowane uruchomienie GUI albo procesu `filees`
(od 2026-11-25; wcześniej tylko GUI) dostaje niezmienny
znacznik w `tmp/desktop-memory-watch/starts/`, z PID, UTC startu, opcjonalną
wersją pliku i SHA-256 pliku obrazu odczytanego przy pierwszej obserwacji.
Hash jest identyfikatorem pliku na dysku w chwili odczytu, a nie dowodem
zawartości załadowanego obrazu procesu. Gdy odczyt pliku się nie uda, seria
PID/czas startu pozostaje poprawna bez hasha. Krótkotrwałe procesy `filees`
są zachowane w próbkach i znacznikach, lecz nie są automatycznie uznawane za
demona; analiza odróżnia je po czasie życia. Hash pozwala przypisać demona do
wydania także wtedy, gdy wdrożono go bez GUI.

Obserwator wykrywa procesy obecne przy próbkowaniu. Wersja, która uruchomi
się i zakończy całkowicie między dwiema próbkami, może nie zostać zauważona.
Nieobecny proces lub błąd odczytu nie oznacza zerowego użycia pamięci.
Sumy WebView2 wolno porównywać tylko przy `webview_discovery=available` i bez
błędów odczytu potomków. Dla trendu porównuj ten sam PID **i** `started_utc`;
podobny hash po restarcie nie skleja dwóch serii. Zadanie nie kasuje próbek.
Przy 2 minutach odstępu koszt dysku wynosi orientacyjnie 8–10 MiB dziennie
i narasta bez automatycznej retencji.

```powershell
./tools/desktop-memory-watch.ps1 -Action Pause
./tools/desktop-memory-watch.ps1 -Action Resume
```

`Pause` wstrzymuje tylko to zadanie i zachowuje wszystkie dane. `Resume`
wznawia zadanie i uruchamia pierwszą próbkę od razu. Wynik `Status` oraz
nową próbkę sprawdź po instalacji; sama obecność zadania nie dowodzi, że
Windows udostępnił liczniki procesów i hosta.

Zadanie Windows zbiera próbki także wtedy, gdy maintainer jest zamknięty, o ile
użytkownik jest zalogowany. Osobna zaplanowana analiza w maintainer wymaga
włączonej aplikacji i może zgłosić nową serię później niż sam kolektor.

Krótki ręcznie oznaczony cykl i znaczniki faz pracy są opisane w
`DESKTOP_MEMORY_CYCLE.md`. Ciągły obserwator nie zgaduje rozpoczęcia ani
końca commitu z samych liczników.
