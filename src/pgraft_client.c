/*-------------------------------------------------------------------------
 *
 * pgraft_client.c
 *      The background worker's side of the client port
 *
 * The Go layer serves HTTP on threads that may not call PostgreSQL.  Whatever
 * needs the key/value store is queued there (src/client_queue.go), and the
 * worker takes it out, serves it and hands the answer back from here, on its
 * own thread.  The calls go from C to Go only.
 *
 * Copyright (c) 2024-2025, pgElephant, Inc.
 *
 *-------------------------------------------------------------------------
 */

#include "postgres.h"

#include "lib/stringinfo.h"
#include "storage/lwlock.h"
#include "utils/memutils.h"
#include "utils/timestamp.h"

#include "../include/pgraft_client.h"
#include "../include/pgraft_go.h"
#include "../include/pgraft_kv.h"

/* Requests served before the worker looks after its other duties. */
#define PGRAFT_CLIENT_SERVE_MAX		64

/* How often to try to open the port, and how many failures to log one of. */
#define PGRAFT_CLIENT_RETRY_MS		5000
#define PGRAFT_CLIENT_RETRY_LOG		12

/*
 * Serve one kind of request: read the payload, which is followed by a NUL,
 * append the answer to "answer" and return PGRAFT_CLIENT_OK, or another
 * status with a message as the answer.  An ERROR fails the request alone.
 * Memory is freed afterwards.  The worker does nothing else meanwhile, so a
 * handler must not wait, for a commit least of all: the Go side proposes, and
 * asks the worker for the outcome once the entry has been applied.
 */
typedef int (*pgraft_client_handler) (const char *data, size_t len,
									  StringInfo answer);

static int	pgraft_client_health(const char *data, size_t len, StringInfo answer);

/* The handlers, by kind of request */
static const pgraft_client_handler pgraft_client_handlers[] = {
	[PGRAFT_CLIENT_REQ_HEALTH] = pgraft_client_health,
};

static pgsocket client_wake_fd = PGINVALID_SOCKET;

void
pgraft_client_start(void)
{
	static bool done = false;
	static int	failures = 0;
	static TimestampTz retry_at = 0;
	char		reason[512];
	int			fd = -1;
	int			rc;

	if (done || (failures > 0 && GetCurrentTimestamp() < retry_at))
		return;

	rc = pgraft_go_client_start(&fd, reason, sizeof(reason));
	if (rc >= 0)
	{
		done = true;
		if (rc == 0)
			client_wake_fd = fd;
		if (failures > 0)
			ereport(LOG,
					(errmsg("pgraft: the client port is open after %d failed attempts",
							failures)));
		return;
	}

	if (failures % PGRAFT_CLIENT_RETRY_LOG == 0)
		ereport(WARNING,
				(errmsg("pgraft: could not open the client port: %s", reason),
				 errdetail("Raft is running, but clients cannot connect to this node. The attempt is repeated every %d seconds.",
						   PGRAFT_CLIENT_RETRY_MS / 1000),
				 errhint("Check \"pgraft.listen_client_urls\", and whether another process uses the port.")));
	failures++;
	retry_at = TimestampTzPlusMilliseconds(GetCurrentTimestamp(),
										   PGRAFT_CLIENT_RETRY_MS);
}

pgsocket
pgraft_client_wake_fd(void)
{
	return client_wake_fd;
}

/*
 * The store can be read: its lock is free and its memory attached.
 */
static int
pgraft_client_health(const char *data, size_t len, StringInfo answer)
{
	(void) data;
	(void) len;
	(void) answer;

	(void) pgraft_kv_get_revision();
	return PGRAFT_CLIENT_OK;
}

void
pgraft_client_serve(void)
{
	static MemoryContext client_ctx = NULL;
	MemoryContext caller_ctx = CurrentMemoryContext;
	pgraft_client_request req;
	int			n;

	if (client_ctx == NULL)
		client_ctx = AllocSetContextCreate(TopMemoryContext,
										   "pgraft client request",
										   ALLOCSET_DEFAULT_SIZES);

	for (n = 0; n < PGRAFT_CLIENT_SERVE_MAX; n++)
	{
		volatile int status = PGRAFT_CLIENT_UNKNOWN;
		StringInfoData answer;

		if (!pgraft_go_client_next((uint64) pgraft_kv_get_log_position(), &req))
			break;

		MemoryContextSwitchTo(client_ctx);
		initStringInfo(&answer);

		PG_TRY();
		{
			if (req.kind > 0 && req.kind < (int) lengthof(pgraft_client_handlers) &&
				pgraft_client_handlers[req.kind] != NULL)
				status = pgraft_client_handlers[req.kind] (req.data, req.data_len,
														   &answer);
			else
				appendStringInfo(&answer, "unknown request %d", req.kind);
		}
		PG_CATCH();
		{
			ErrorData  *edata;

			MemoryContextSwitchTo(client_ctx);
			edata = CopyErrorData();
			FlushErrorState();
			LWLockReleaseAll();

			ereport(WARNING,
					(errmsg("pgraft: client request %d failed: %s",
							req.kind, edata->message)));
			status = PGRAFT_CLIENT_FAILED;
			initStringInfo(&answer);
			appendStringInfoString(&answer, edata->message);
		}
		PG_END_TRY();

		pgraft_go_client_complete(req.id, status, answer.data, answer.len);
		free(req.data);
		MemoryContextSwitchTo(caller_ctx);
		MemoryContextReset(client_ctx);
	}
}
