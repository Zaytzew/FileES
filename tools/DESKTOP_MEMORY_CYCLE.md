# Krótki cykl pomiaru pamięci desktopu

Ten pomiar jest zewnętrzny: nie zmienia demona ani GUI, nie wywołuje IPC ani GC
i nie czyta treści procesów. Stary tydzień S12 i jego zadanie Harmonogramu
pozostają osobno. Nowy cykl zapisuje pliki tylko w wybranym nowym katalogu
pod `tmp/`; nie włączono automatycznie żadnego zadania.

Ciągła obserwacja kolejnych startów GUI jest osobnym trybem, opisanym w
`DESKTOP_MEMORY_WATCH.md`.

## Uruchomienie bez migających okien

Z już otwartego terminala PowerShell, w katalogu projektu:

```powershell
$cycle = Join-Path (Resolve-Path 'tmp').Path ('memory-cycle-' + (Get-Date -Format 'yyyyMMdd-HHmmss'))
./tools/desktop-memory-cycle.ps1 -Action SelfTest
./tools/desktop-memory-cycle.ps1 -Action Start -OutputDirectory $cycle -IntervalMinutes 2 -DurationMinutes 240
```

Jeśli Windows PowerShell blokuje bezpośrednie uruchomienie `.ps1`, te same
polecenia można wywołać z już otwartego terminala przez
`powershell.exe -NoProfile -ExecutionPolicy Bypass -File <ścieżka-skryptu>`;
ustawienie dotyczy tylko tego procesu. Ukryty pomocnik używa go sam.

`Start` uruchamia **jeden** pomocniczy proces PowerShell bez tworzenia okna
(`CreateNoWindow`), zamiast otwierać nowe okno przy każdej próbce. Nie wymaga
zadania Harmonogramu. Proces pracuje w sesji użytkownika; wylogowanie albo
wyłączenie komputera kończy go i pozostawia lukę w próbkach. Po uśpieniu
wznawia zbieranie w ramach tego samego cyklu, pomijając stracone terminy.

Pierwsza próbka jest planowana po kilku sekundach. Dla każdego cyklu użyj
**nowego** katalogu. Domyślnie jest 2 minuty między próbami i 4 godziny
czasu trwania. Nieobecne terminy są lukami, nie zerami. Blokada pozwala
działać tylko jednemu nowemu cyklowi pomiarowemu naraz.

## Znaczniki pracy

Znaczniki można dodać z istniejącego terminala, bez nowego okna. Zawierają
tylko czas, fazę i opcjonalne **sumy**, bez nazw i identyfikatorów:

```powershell
./tools/measure-desktop-memory.ps1 -OutputDirectory $cycle -MarkerPhase baseline
./tools/measure-desktop-memory.ps1 -OutputDirectory $cycle -MarkerPhase work_start
./tools/measure-desktop-memory.ps1 -OutputDirectory $cycle -MarkerPhase work_end -RepositoryCount 3 -ItemCount 42 -PayloadBytes 123456
./tools/measure-desktop-memory.ps1 -OutputDirectory $cycle -MarkerPhase quiet_start
./tools/measure-desktop-memory.ps1 -OutputDirectory $cycle -MarkerPhase cycle_end
```

Zalecana kolejność: 20–30 minut bazy przed publikacją, oznaczona partia
publikacji, 30–60 minut uspokojenia i dalsze 60–120 minut spokojnej pracy.
„Spokojna” jest opisem fazy, a nie dowodem braku wszystkich zdarzeń w tle.

Każda próbka v2 zapisuje PID i czas startu, private bytes, working set,
uchwyty, wątki, skumulowany czas CPU i, jeśli CIM je udostępni, skumulowane
bajty odczytu/zapisu procesu. Zapisuje także potwierdzonych potomków WebView2
oraz presję RAM/commit hosta. Brak wartości opcjonalnej nie jest zerem.
CPU i I/O są licznikami skumulowanymi: w analizie porównuj ich różnice
wyłącznie dla tego samego PID i czasu startu. WebView2 sumuj tylko przy
`webview_discovery=available` i bez błędów odczytu potomków.
Pomocniczy PowerShell sam używa części RAM, więc odczyty wolnej pamięci
hosta obejmują również jego koszt; private bytes FileES pozostają osobne.

## Kontrola i zatrzymanie

```powershell
./tools/desktop-memory-cycle.ps1 -Action Status -OutputDirectory $cycle
./tools/desktop-memory-cycle.ps1 -Action Stop -OutputDirectory $cycle
```

`Stop` zapisuje prośbę o zakończenie bieżącego cyklu i zachowuje wszystkie
próbki. Proces kończy pracę zwykle w ciągu dwóch sekund; `Status` pokazuje,
czy nadal trzyma blokadę. Po wyznaczonym końcu nie pobiera nowych próbek.
Warto sprawdzić liczbę próbek po pierwszych 5–10 minutach; syntetyczny
`SelfTest` nie potwierdza jeszcze odczytu liczników na danym hoście.

Werdykt zewnętrznego pomiaru może powiązać wzrost z fazą pracy i wykazać
skok, plateau lub dalszy trend przy tym samym procesie. Nie wskazuje sam
rozmiaru żywej sterty Go, map ani kolejek. Do przypisania konkretnego
mechanizmu potrzebny byłby późniejszy, osobno zdecydowany pomiar tych sum.
