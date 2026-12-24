"""TCP links that can be cut, to take a node off the network in a test.

A cut link behaves like a network that drops packets, as PgraftProxy.pm does
for the peers of pgraft: neither side is told, connections stay open, new ones
are accepted, and what is sent is lost.  A connection that has lost data is
closed when the link is healed.  The proxy does not look at the data, so it
works with TLS, and it needs no privileges.
"""

import asyncio
import threading


class _Connection:
    def __init__(self, link, writer):
        self.link = link
        self.writers = [writer]
        self.lost = False
        self.healed = asyncio.Event()


class _Link:
    def __init__(self, target):
        self.target = target
        self.cut = False
        self.connections = set()


class Proxy:
    """Named links, each from a port of 127.0.0.1 to another one."""

    def __init__(self):
        self._links = {}
        self._servers = []
        self._loop = asyncio.new_event_loop()
        self._thread = threading.Thread(target=self._loop.run_forever, daemon=True)
        self._thread.start()

    def add(self, name, port, target):
        self._run(self._add(name, port, target))

    def cut(self, names):
        """Lose everything on these links.  In effect when this returns."""
        self._run(self._set_cut(names))

    def heal(self, names):
        self._run(self._heal(names))

    def stop(self):
        self._run(self._stop())
        self._loop.call_soon_threadsafe(self._loop.stop)
        self._thread.join(10)

    def _run(self, coroutine):
        return asyncio.run_coroutine_threadsafe(coroutine, self._loop).result(30)

    async def _add(self, name, port, target):
        link = self._links[name] = _Link(target)
        self._servers.append(await asyncio.start_server(
            lambda reader, writer: self._serve(link, reader, writer), '127.0.0.1', port))

    async def _set_cut(self, names):
        for name in names:
            self._links[name].cut = True

    async def _heal(self, names):
        for name in names:
            link = self._links[name]
            link.cut = False
            for connection in link.connections:
                if connection.lost:
                    self._drop(connection)

    async def _stop(self):
        for server in self._servers:
            server.close()
        for link in self._links.values():
            for connection in link.connections:
                self._drop(connection)

    @staticmethod
    def _drop(connection):
        connection.healed.set()
        for writer in connection.writers:
            writer.transport.abort()

    async def _serve(self, link, reader, writer):
        connection = _Connection(link, writer)
        link.connections.add(connection)
        try:
            if link.cut:
                # It never gets through, however long it waits.
                connection.lost = True
                await self._pump(connection, reader, None)
                return
            try:
                far_reader, far_writer = await asyncio.open_connection('127.0.0.1', link.target)
            except OSError:
                return              # the server is down
            connection.writers.append(far_writer)
            await asyncio.gather(self._pump(connection, reader, far_writer),
                                 self._pump(connection, far_reader, writer))
        except OSError:
            pass
        finally:
            link.connections.discard(connection)
            for w in connection.writers:
                w.transport.abort() if connection.lost else w.close()

    @staticmethod
    async def _pump(connection, reader, writer):
        """Pass on what one side sends until it closes the connection."""
        while True:
            try:
                data = await reader.read(65536)
            except OSError:
                data = None         # a reset
            if connection.link.cut or connection.lost:
                connection.lost = True
                if not data:
                    # The other side must not learn of it.
                    await connection.healed.wait()
                    return
                continue
            if data is None:
                raise ConnectionResetError
            if not data:
                if writer.can_write_eof():
                    writer.write_eof()
                return
            writer.write(data)
            await writer.drain()
