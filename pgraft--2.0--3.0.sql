/*
 * pgraft--2.0--3.0.sql
 *
 * Upgrade from pgraft 2.0 to 3.0.  3.0 is in development; changes to the
 * SQL objects are added here as they are made.
 */

\echo Use "ALTER EXTENSION pgraft UPDATE TO '3.0'" to load this file. \quit

-- Hand leadership to another voting member before maintenance on the
-- leader.  Run on the leader; returns the new leader's ID.  Without an
-- argument the follower with the most up to date log takes over.
CREATE OR REPLACE FUNCTION pgraft.transfer_leadership(node_id integer)
RETURNS integer
LANGUAGE C
STRICT
AS 'pgraft', 'pgraft_transfer_leadership';

CREATE OR REPLACE FUNCTION pgraft.transfer_leadership()
RETURNS integer
LANGUAGE C
AS 'pgraft', 'pgraft_transfer_leadership';

REVOKE ALL ON FUNCTION pgraft.transfer_leadership(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION pgraft.transfer_leadership() FROM PUBLIC;
