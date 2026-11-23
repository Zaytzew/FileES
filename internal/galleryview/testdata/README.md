# Galeria ↔ FileES: wektory zgodności właściciela, v1

W katalogu `owner/` są dwa wzorcowe dokumenty wygenerowane przez FileES.
W instalacji oba należą do katalogu o nazwie z pola `realm_id`.
Można skopiować fixture do testu czytnika; porównuje się JSON, nie
wcięcia ani końce linii. Dane są syntetyczne, bez aktywacji i kluczy.

| Widok | Płot | Oczekiwany wynik polityki |
| --- | --- | --- |
| wzorcowy, r1 | brak pliku | można obsłużyć właściciela w granicach projekcji |
| wzorcowy, r1 | wzorcowy, committed r2 | 503 policy_pending |
| jak wyżej, tylko podniesiony epoch | committed r2 | nadal 503 |
| aktualny widok z r2 lub wyższej | committed r2 | płot spełniony |
| dowolna poprawna rewizja | zmiana pending | 503 |
| poprawny, own: [], incoming: [] | brak pliku | poprawna pusta galeria, nie 503 |
| brak, nieczytelny lub niezgodny realm | dowolny | odmowa, nie pusta galeria |
| poprawny | uszkodzony lub nieczytelny plik | odmowa, nie brak płotu |

Ten etap weryfikuje producenta bajtów na rzeczywistym, izolowanym SVN.
Nie instaluje producenta, nie przyznaje dostępu i nie testuje procesu czytnika.
Trwała publikacja ma osobne testy w publisher_unix_test.go. Przed podłączeniem
do serwera potrzebny jest właścicielski bilet i rzeczywiste potwierdzenie
zakończenia wcześniejszych zapisów, także dzieci osieroconego workera.
