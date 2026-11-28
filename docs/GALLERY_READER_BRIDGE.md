# Galeria: otwarcie czytnika z dodatku desktopowego

Po połączeniu z lokalnym demonem sprawdź w `system.hello` zdolność
`gallery.exec`. Pobierz `gallery.context`: wymagane są lokalne pole `exec`,
stan `supported` dla wybranego serwera i `galeria.reader/v1` na liście
`reader`. Przykład wyniku: `contracttests/testdata/gallery/context-exec.json`.
Ścieżka dotyczy aktualnej instalacji; pobierz ją ponownie po restarcie lub
aktualizacji. Nie zgaduj jej z PATH. W wydaniu Store nie jest ogłaszana.

Uruchom wskazany program bez powłoki, przekazując osobne argumenty:
`gallery-exec -server <server_id> -contract galeria.reader/v1`. Nie podawaj
adresu, klucza, komendy SSH ani realmu. Nie uruchamiaj demona w zastępstwie.
Pola identyfikacji w odpowiedzi nie są tokenem dostępu.

Wejście i wyjście to dwukierunkowy strumień bajtów. Stderr zbieraj osobno;
nie łącz go ze stdout. Zamknij wejście po zakończeniu sesji. Kod zakończenia
jest kodem czytnika (również 75); awaria połączenia daje 255. Przy odmowie
lokalnej stderr zawiera kod i klucz ze słownika FileES:

| Klucz | Znaczenie |
|---|---|
| `gallery.contract_unsupported` | Niewłaściwe argumenty lub kontrakt (64) |
| `gallery.daemon_unavailable` | Nie można uzyskać odpowiedzi demona (69) |
| `gallery.server_unknown` | Nieznany serwer (69) |
| `gallery.profile_inactive` | Profil odłączony, brakujący lub zastąpiony (69) |
| `gallery.reader_unsupported` | Instalacja lub serwer nie obsługuje tego czytnika (69) |
| `gallery.reader_unavailable` | Brak aktualnego potwierdzenia (69) lub brak nadzoru nad procesem (75) |

Komenda nie inicjuje indeksowania. Dokument opisuje klienta, nie stan
wdrożenia czytnika na poszczególnych serwerach.
