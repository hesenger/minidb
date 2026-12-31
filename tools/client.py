"""Starts a minidb server and talks to it, with nothing but the Python library.

Only what the tools here need: simple statements, and every value as text.
"""
import os, socket, struct, subprocess, tempfile

MINIDB = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "minidb")


class Error(Exception): pass


class Connection:
    def __init__(self, address, database):
        host, port = address.split(":")
        self.sock = socket.create_connection((host, int(port)))
        self.sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        self.file = self.sock.makefile("rb", 1 << 20)
        hello = struct.pack("!I", 196608) + b"user\0tools\0database\0" + database.encode() + b"\0\0"
        self.sock.sendall(struct.pack("!I", len(hello) + 4) + hello)
        self._answer()

    def query(self, sql):
        """The names of the columns and the rows, with None for NULL."""
        text = sql.encode() + b"\0"
        self.sock.sendall(b"Q" + struct.pack("!I", len(text) + 4) + text)
        return self._answer()

    def _answer(self):
        names, rows, error = [], [], None
        while True:
            head = self.file.read(5)
            if len(head) < 5: raise error or Error("the server closed the connection")
            kind, size = struct.unpack("!cI", head)
            body = self.file.read(size - 4)
            if kind == b"D":
                at, row = 2, []
                for _ in range(struct.unpack_from("!H", body)[0]):
                    n = struct.unpack_from("!i", body, at)[0]
                    at += 4
                    if n < 0: row.append(None); continue
                    row.append(body[at:at + n].decode()); at += n
                rows.append(row)
            elif kind == b"T":
                at = 2
                for _ in range(struct.unpack_from("!H", body)[0]):
                    end = body.index(b"\0", at)
                    names.append(body[at:end].decode()); at = end + 19
            elif kind == b"E":
                error = Error({f[:1].decode(): f[1:].decode() for f in body.split(b"\0") if f}.get("M"))
            elif kind == b"Z":
                if error: raise error
                return names, rows

    def close(self):
        self.file.close(); self.sock.close()


class Server:
    """A server on a free port, on a folder that lasts as long as it unless given."""
    def __init__(self, folder=None, program=MINIDB):
        self.own = None if folder else tempfile.TemporaryDirectory()
        self.folder = folder or self.own.name
        self.process = subprocess.Popen([program, self.folder, "0"], stderr=subprocess.PIPE, text=True)
        line = self.process.stderr.readline()
        if not line.startswith("listening on "): raise Error(line.strip() or "the server did not start")
        self.address = line.split()[-1]

    def connect(self, database="main"): return Connection(self.address, database)

    def create(self, name):
        c = self.connect(); c.query(f"CREATE DATABASE {name}"); c.close()
        return self.connect(name)

    def __enter__(self): return self

    def __exit__(self, *_):
        self.process.kill(); self.process.wait(); self.process.stderr.close()
        if self.own: self.own.cleanup()
