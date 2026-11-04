/* Asking the daemon for a path, over this process's own stdin and stdout.
 *
 * The helper could speak the daemon's IPC itself, but that would put JSON, a
 * socket and a contract into C for no gain. The split stays where it was:
 * the daemon knows Subversion, the helper knows the shell, and the call
 * between them is one line each way.
 *
 *   helper -> daemon   fetch    <TAB> id <TAB> offset <TAB> length <TAB> identity <TAB> process
 *   daemon -> helper   ok       <TAB> id <TAB> absolute path
 *                      err      <TAB> id <TAB> reason
 *   helper -> daemon   hydrated <TAB> id <TAB> identity      (bytes handed over)
 *   daemon -> helper   revert   <TAB> id <TAB> absolute path (connect.c)
 *   helper -> daemon   reverted <TAB> id <TAB> HRESULT
 *   daemon -> helper   state-set <TAB> id <TAB> relative path <TAB> USN <TAB> 0|1
 *   helper -> daemon   state-set <TAB> id <TAB> HRESULT
 *
 * process is the image path of the program opening the file, so the daemon
 * can refuse a program that tries to download a whole anchor. hydrated tells
 * the daemon the file is complete on disk: only then may Subversion read it,
 * because reading a placeholder that is still partial would ask for it again.
 *
 * Callbacks arrive on several thread pool threads at once, so requests carry
 * an id and one reader thread hands each answer to the thread waiting for it.
 * Answers may come back in any order; the daemon is free to serialize the
 * work behind them, which it does anyway for a working copy.
 */
#include "filees_cfapi.h"

#include <stdio.h>
#include <string.h>
#include <limits.h>
#include <stdlib.h>
#include <errno.h>

#define FILEES_BRIDGE_SLOTS 64

struct slot {
    int used;
    int id;
    int ok;
    int kind; /* 1 = fetch; 2 = typed delete; 3 = typed rename, never interchangeable */
    int answered;
    HANDLE done;
    WCHAR path[FILEES_CFAPI_MAX_PATH];
};

static CRITICAL_SECTION g_lock;
static struct slot g_slots[FILEES_BRIDGE_SLOTS];
static int g_next_id = 1;
static int g_started;
static int g_fetch_trace;
static DWORD g_tree_thread;
static char g_tree_token[64];
static LONG g_mutation_events;

void filees_bridge_start(void)
{
    char enabled[4] = {0};
    g_fetch_trace = GetEnvironmentVariableA("FILEES_CFAPI_FETCH_TRACE", enabled, sizeof enabled) == 1 && enabled[0] == '1';
    InitializeCriticalSection(&g_lock);
    g_started = 1;
}

/* Shares the opt-in collector and its disk/backpressure limits. A separate
 * token namespace binds one serial metadata command, never a download grant.
 * Diagnostic output is bounded even if a reconnect/retry loop persists. */
void filees_bridge_trace_mutation(const CF_CALLBACK_INFO *info, const char *phase, ULONGLONG file_id, HRESULT result)
{
    FILETIME now;
    ULARGE_INTEGER ticks;
    LONG count, seen;
    if (!g_started || !g_fetch_trace) return;
    count = InterlockedCompareExchange(&g_mutation_events, 0, 0);
    do {
        if (count >= 8193) return;
        seen = InterlockedCompareExchange(&g_mutation_events, count + 1, count);
        if (seen == count) { ++count; break; }
        count = seen;
    } while (1);
    if (count == 8193) phase = "tree_trace_limit";
    GetSystemTimePreciseAsFileTime(&now);
    ticks.LowPart = now.dwLowDateTime; ticks.HighPart = now.dwHighDateTime;
    EnterCriticalSection(&g_lock);
    printf("fetch-timing\t{\"schema\":\"filees.cfapi-fetch-native/v1\",\"phase\":\"%s\",\"id\":0,\"operation\":\"%s\",\"at_ms\":%llu,\"provider_pid\":%lu,\"callback_tid\":%lu,\"requester_pid\":%lu,\"file_id\":\"%016llx\",\"request_key\":\"%016llx\",\"transfer_key\":\"%016llx\",\"flags\":0,\"offset\":0,\"length\":0,\"elapsed_ms\":0,\"hr\":%lu}\n",
        phase, g_tree_thread == GetCurrentThreadId() ? g_tree_token : "", ticks.QuadPart/10000-11644473600000ULL,
        (unsigned long)GetCurrentProcessId(), (unsigned long)GetCurrentThreadId(),
        (unsigned long)(info && info->ProcessInfo ? info->ProcessInfo->ProcessId : 0),
        info ? (ULONGLONG)info->FileId.QuadPart : file_id,
        info ? (ULONGLONG)info->RequestKey.QuadPart : 0ULL,
        info ? (ULONGLONG)info->TransferKey.QuadPart : 0ULL, (unsigned long)result);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_tree_begin(const char *token)
{
    const char *p;
    if (!g_fetch_trace || !token || strncmp(token, "state-", 6) ||
        token[6] < '1' || token[6] > '9' || strlen(token) >= sizeof g_tree_token) return;
    for (p = token + 6; *p; ++p) if (*p < '0' || *p > '9') return;
    EnterCriticalSection(&g_lock);
    strcpy_s(g_tree_token, sizeof g_tree_token, token);
    g_tree_thread = GetCurrentThreadId();
    LeaveCriticalSection(&g_lock);
    filees_bridge_trace_mutation(NULL, "tree_begin", 0, S_OK);
}

void filees_bridge_tree_end(HRESULT result)
{
    filees_bridge_trace_mutation(NULL, "tree_end", 0, result);
    if (!g_fetch_trace) return;
    EnterCriticalSection(&g_lock);
    g_tree_token[0] = 0;
    g_tree_thread = 0;
    LeaveCriticalSection(&g_lock);
}

/* Optional metadata on the already drained stdout protocol. No paths, command
 * lines or document identities. Requester PID is not the callback thread ID. */
void filees_bridge_trace_fetch(const CF_CALLBACK_INFO *info, const char *phase, int id,
    DWORD flags, LONGLONG offset, LONGLONG length, ULONGLONG elapsed, HRESULT result)
{
    FILETIME now;
    ULARGE_INTEGER ticks;
    if (!g_fetch_trace) return;
    GetSystemTimePreciseAsFileTime(&now);
    ticks.LowPart = now.dwLowDateTime; ticks.HighPart = now.dwHighDateTime;
    EnterCriticalSection(&g_lock);
    printf("fetch-timing\t{\"schema\":\"filees.cfapi-fetch-native/v1\",\"phase\":\"%s\",\"id\":%d,\"at_ms\":%llu,\"provider_pid\":%lu,\"callback_tid\":%lu,\"requester_pid\":%lu,\"file_id\":\"%016llx\",\"request_key\":\"%016llx\",\"transfer_key\":\"%016llx\",\"flags\":%lu,\"offset\":%lld,\"length\":%lld,\"elapsed_ms\":%llu,\"hr\":%lu}\n",
        phase,id,ticks.QuadPart/10000-11644473600000ULL,(unsigned long)GetCurrentProcessId(),(unsigned long)GetCurrentThreadId(),
        (unsigned long)(info && info->ProcessInfo ? info->ProcessInfo->ProcessId : 0),
        info ? (ULONGLONG)info->FileId.QuadPart : 0ULL, info ? (ULONGLONG)info->RequestKey.QuadPart : 0ULL,
        info ? (ULONGLONG)info->TransferKey.QuadPart : 0ULL,(unsigned long)flags,offset,length,elapsed,(unsigned long)result);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

static struct slot *take_slot(int *id, int kind)
{
    int i;
    EnterCriticalSection(&g_lock);
    /* Never wrap and accidentally deliver a late reply to a reused token. */
    if (g_next_id == INT_MAX) { LeaveCriticalSection(&g_lock); return NULL; }
    for (i = 0; i < FILEES_BRIDGE_SLOTS; ++i) {
        if (!g_slots[i].used) {
            g_slots[i].used = 1;
            g_slots[i].ok = 0;
            g_slots[i].kind = kind;
            g_slots[i].answered = 0;
            g_slots[i].id = g_next_id++;
            g_slots[i].path[0] = L'\0';
            *id = g_slots[i].id;
            LeaveCriticalSection(&g_lock);
            return &g_slots[i];
        }
    }
    LeaveCriticalSection(&g_lock);
    return NULL;
}

static void release_slot(struct slot *slot)
{
    EnterCriticalSection(&g_lock);
    slot->used = 0;
    LeaveCriticalSection(&g_lock);
}

/* One line out, under the lock: two callbacks writing at once would produce a
 * line the daemon cannot read, and it would look like a protocol bug on the
 * far side. */
static int send_request(int id, LONGLONG offset, LONGLONG length, const WCHAR *identity, const WCHAR *process)
{
    char utf8[FILEES_CFAPI_MAX_IDENTITY * 4];
    char image[FILEES_CFAPI_MAX_PATH * 4];
    int written;
    if (!WideCharToMultiByte(CP_UTF8, 0, identity, -1, utf8, (int)sizeof utf8, NULL, NULL)) return 0;
    if (strchr(utf8, '\t') || strchr(utf8, '\n')) return 0;
    /* An unreadable image path is not a reason to refuse the file; the
     * daemon then only knows that it does not know who asked. */
    if (!process || !WideCharToMultiByte(CP_UTF8, 0, process, -1, image, (int)sizeof image, NULL, NULL) ||
        strchr(image, '\t') || strchr(image, '\n'))
        strcpy_s(image, sizeof image, "?");
    EnterCriticalSection(&g_lock);
    written = printf("fetch\t%d\t%lld\t%lld\t%s\t%s\n", id, offset, length, utf8, image);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
    return written > 0;
}

/* filees_bridge_answer is called by the reader thread for every line the
 * daemon sends. An answer for a request nobody waits for any more (a cancelled
 * fetch, a timed out one) is dropped rather than treated as an error. */
void filees_bridge_answer(char *line)
{
    char *kind = line, *cursor, *rest;
    char *end_id;
    long parsed_id;
    int id, i;
    cursor = strchr(line, '\t');
    if (!cursor) return;
    *cursor++ = '\0';
    rest = strchr(cursor, '\t');
    if (!rest) return;
    *rest++ = '\0';
    errno = 0;
    parsed_id = strtol(cursor, &end_id, 10);
    if (errno || *cursor < '1' || *cursor > '9' || *end_id || parsed_id <= 0 || parsed_id >= INT_MAX) return;
    id = (int)parsed_id;
    EnterCriticalSection(&g_lock);
    for (i = 0; i < FILEES_BRIDGE_SLOTS; ++i) {
        if (!g_slots[i].used || g_slots[i].id != id) continue;
        if (g_slots[i].kind == 2 || g_slots[i].kind == 3) {
            /* Typed, canonical, exact token. A fetch 'ok' cannot authorize
             * deletion even if it happens to carry the same numeric id. */
            const char *allow = g_slots[i].kind == 2 ? "delete-allow" : "rename-allow";
            const char *deny = g_slots[i].kind == 2 ? "delete-deny" : "rename-deny";
            if (strcmp(kind, allow) && strcmp(kind, deny)) break;
            if (strcmp(rest, "1") || g_slots[i].answered) break;
            g_slots[i].answered = 1;
            g_slots[i].ok = !strcmp(kind, allow);
            SetEvent(g_slots[i].done);
            break;
        }
        if (strcmp(kind, "ok") && strcmp(kind, "err")) break;
        g_slots[i].ok = !strcmp(kind, "ok") &&
                        MultiByteToWideChar(CP_UTF8, 0, rest, -1, g_slots[i].path, FILEES_CFAPI_MAX_PATH) > 0;
        SetEvent(g_slots[i].done);
        break;
    }
    LeaveCriticalSection(&g_lock);
}

int filees_bridge_request(const CF_CALLBACK_INFO *info, DWORD flags, const WCHAR *identity, const WCHAR *process, LONGLONG offset, LONGLONG length,
                          filees_bridge_waiting waiting, void *context, WCHAR *path, int *id_out)
{
    struct slot *slot;
    int id = 0, ok = 0;
    ULONGLONG started = GetTickCount64();
    if (!g_started) return 0;
    slot = take_slot(&id, 1);
    if (!slot) { filees_bridge_trace_fetch(info,"capacity_refused",0,flags,offset,length,0,HRESULT_FROM_WIN32(ERROR_BUSY)); return 0; }
    if (!slot->done) slot->done = CreateEventW(NULL, FALSE, FALSE, NULL);
    if (!slot->done) {
        release_slot(slot);
        return 0;
    }
    ResetEvent(slot->done);
    if (id_out) *id_out = id;
    filees_bridge_trace_fetch(info,"request",id,flags,offset,length,0,S_OK);
    if (!send_request(id, offset, length, identity, process)) {
        release_slot(slot);
        return 0;
    }
    /* Waiting in one second steps rather than one long wait: the caller uses
     * the gaps to tell Windows the download is still going, which is what
     * keeps Explorer and the application from giving up on the handle. */
    for (;;) {
        DWORD waited = WaitForSingleObject(slot->done, 1000);
        if (waited == WAIT_OBJECT_0) {
            ok = slot->ok;
            if (ok) wcscpy_s(path, FILEES_CFAPI_MAX_PATH, slot->path);
            break;
        }
        if (waited != WAIT_TIMEOUT) break;
        if (waiting && !waiting(context)) break;
    }
    release_slot(slot);
    filees_bridge_trace_fetch(info,"daemon_answer",id,flags,offset,length,GetTickCount64()-started,ok?S_OK:E_FAIL);
    return ok;
}

void filees_bridge_say_hydrated(int id, const WCHAR *identity)
{
    char utf8[FILEES_CFAPI_MAX_IDENTITY * 4];
    if (!WideCharToMultiByte(CP_UTF8, 0, identity, -1, utf8, (int)sizeof utf8, NULL, NULL)) return;
    EnterCriticalSection(&g_lock);
    printf("hydrated\t%d\t%s\n", id, utf8);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

/* Candidate only: successful transfer of the requested range. Whole-file
 * residency is verified independently by the daemon, never inferred from EOF. */
void filees_bridge_say_fetched(int id, const WCHAR *identity)
{
    char utf8[FILEES_CFAPI_MAX_IDENTITY * 4];
    if (!WideCharToMultiByte(CP_UTF8, 0, identity, -1, utf8, (int)sizeof utf8, NULL, NULL)) return;
    EnterCriticalSection(&g_lock);
    printf("fetched\t%d\t%s\n", id, utf8);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

/* The answer to a revert shares stdout with fetch requests, so it goes out
 * under the same lock: one line, never interleaved with another. */
void filees_bridge_say_reverted(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("reverted\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_state_set(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("state-set\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_stream_set(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("stream-set\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_directory_set(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("directory-set\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_release_prepared(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("release-prepared\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_release_restored(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("release-restored\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_tree_set(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("tree-set\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_tree_move(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("tree-moved\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_tree_identity(const char *id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("tree-identity\t%s\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

static int delete_text(const void *identity, DWORD identity_length, const WCHAR *path,
    char *utf8, size_t utf8_size, char *full_path, size_t path_size)
{
    WCHAR wide[FILEES_CFAPI_MAX_IDENTITY];
    size_t length;
    if (!identity || identity_length < sizeof(WCHAR) || identity_length > sizeof wide ||
        identity_length % sizeof(WCHAR) || !path) return 0;
    length = identity_length / sizeof(WCHAR);
    memcpy(wide, identity, identity_length);
    if (wide[length - 1] != L'\0' || wcsnlen(wide, length) != length - 1) return 0;
    return WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, wide, -1, utf8, (int)utf8_size, NULL, NULL) &&
        WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, path, -1, full_path, (int)path_size, NULL, NULL) &&
        !strpbrk(utf8, "\t\r\n") && !strpbrk(full_path, "\t\r\n");
}

#ifdef FILEES_CFAPI_DELETE_PROBE
int filees_bridge_say_delete_probe(const char *phase, DWORD volume,
    LONGLONG root_id, LONGLONG file_id, LONGLONG request, DWORD flags,
    const void *identity, DWORD identity_length, const WCHAR *path, DWORD process)
{
    char utf8[FILEES_CFAPI_MAX_IDENTITY * 4], full_path[FILEES_CFAPI_MAX_PATH * 4];
    int written;
    /* Blobs are length-delimited. Do not read beyond them or ignore suffixes. */
    if (!delete_text(identity, identity_length, path, utf8, sizeof utf8, full_path, sizeof full_path)) return 0;
    EnterCriticalSection(&g_lock);
    written = printf("delete-probe\t%s\t%lu\t%lld\t%lld\t%lld\t%lu\t%s\t%s\t%lu\n",
        phase, (unsigned long)volume, root_id, file_id, request, (unsigned long)flags,
        utf8, full_path, (unsigned long)process);
    if (fflush(stdout)) written = -1;
    LeaveCriticalSection(&g_lock);
    return written > 0;
}
#endif

static int send_delete_frame(const char *kind, int id, DWORD volume,
    LONGLONG root_id, LONGLONG file_id, LONGLONG request, DWORD flags,
    const void *identity, DWORD identity_length, const WCHAR *path, DWORD process)
{
    char utf8[FILEES_CFAPI_MAX_IDENTITY * 4], full_path[FILEES_CFAPI_MAX_PATH * 4];
    int written;
    if (!delete_text(identity, identity_length, path, utf8, sizeof utf8, full_path, sizeof full_path)) return 0;
    EnterCriticalSection(&g_lock);
    written = printf("%s\t%d\t%lu\t%llu\t%llu\t%lld\t%lu\t%s\t%s\t%lu\n",
        kind, id, (unsigned long)volume, (ULONGLONG)root_id, (ULONGLONG)file_id, request,
        (unsigned long)flags, utf8, full_path, (unsigned long)process);
    if (fflush(stdout)) written = -1;
    LeaveCriticalSection(&g_lock);
    return written > 0;
}

int filees_bridge_delete_request(DWORD volume, LONGLONG root_id, LONGLONG file_id,
    LONGLONG request, DWORD flags, const void *identity, DWORD identity_length,
    const WCHAR *path, DWORD process, int *id_out)
{
    struct slot *slot;
    int id, ok = 0;
    if (!g_started || flags || !process || !request) return 0;
    slot = take_slot(&id, 2);
    if (!slot) return 0;
    if (!slot->done) slot->done = CreateEventW(NULL, FALSE, FALSE, NULL);
    if (!slot->done) { release_slot(slot); return 0; }
    ResetEvent(slot->done);
    *id_out = id;
    if (send_delete_frame("delete-request", id, volume, root_id, file_id, request,
        flags, identity, identity_length, path, process) &&
        WaitForSingleObject(slot->done, 10000) == WAIT_OBJECT_0) ok = slot->ok;
    release_slot(slot);
    return ok;
}

void filees_bridge_say_delete_acked(int id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("delete-acked\t%d\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_delete_complete(DWORD volume, LONGLONG root_id, LONGLONG file_id,
    LONGLONG request, DWORD flags, const void *identity, DWORD identity_length,
    const WCHAR *path, DWORD process)
{
    send_delete_frame("delete-complete", 0, volume, root_id, file_id, request,
        flags, identity, identity_length, path, process);
}

static int send_rename_frame(const char *kind, int id, const CF_CALLBACK_INFO *info,
    DWORD flags, const WCHAR *source, const WCHAR *target)
{
    char identity[FILEES_CFAPI_MAX_IDENTITY * 4], from[4097], to[4097];
    int written;
    if (!info->ProcessInfo || !delete_text(info->FileIdentity, info->FileIdentityLength,
        source, identity, sizeof identity, from, sizeof from) || !target ||
        !WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, target, -1, to, sizeof to, NULL, NULL) ||
        strpbrk(to, "\t\r\n") || strlen(identity) > 2048) return 0;
    EnterCriticalSection(&g_lock);
    written = printf("%s\t%d\t%lu\t%llu\t%llu\t%lld\t%lu\t%s\t%s\t%lu\t%s\n",
        kind, id, (unsigned long)info->VolumeSerialNumber,
        (ULONGLONG)info->SyncRootFileId.QuadPart, (ULONGLONG)info->FileId.QuadPart,
        info->RequestKey.QuadPart, (unsigned long)flags, identity, from,
        (unsigned long)info->ProcessInfo->ProcessId, to);
    if (fflush(stdout)) written = -1;
    LeaveCriticalSection(&g_lock);
    return written > 0;
}

int filees_bridge_rename_request(const CF_CALLBACK_INFO *info, DWORD flags,
    const WCHAR *target, int *id_out)
{
    struct slot *slot;
    int id, ok = 0;
    /* Directory, both ends in this sync root; never rename the root itself. */
    if (!g_started || flags != 7 || !info->RequestKey.QuadPart ||
        info->FileId.QuadPart == info->SyncRootFileId.QuadPart) return 0;
    slot = take_slot(&id, 3);
    if (!slot) return 0;
    if (!slot->done) slot->done = CreateEventW(NULL, FALSE, FALSE, NULL);
    if (!slot->done) { release_slot(slot); return 0; }
    ResetEvent(slot->done);
    *id_out = id;
    if (send_rename_frame("rename-request", id, info, flags, info->NormalizedPath, target) &&
        WaitForSingleObject(slot->done, 60000) == WAIT_OBJECT_0) ok = slot->ok;
    release_slot(slot);
    return ok;
}

void filees_bridge_say_rename_acked(int id, HRESULT hr)
{
    EnterCriticalSection(&g_lock);
    printf("rename-acked\t%d\t0x%08lx\n", id, (unsigned long)hr);
    fflush(stdout);
    LeaveCriticalSection(&g_lock);
}

void filees_bridge_say_rename_complete(const CF_CALLBACK_INFO *info,
    DWORD flags, const WCHAR *source)
{
    send_rename_frame("rename-complete", 0, info, flags, source, info->NormalizedPath);
}
