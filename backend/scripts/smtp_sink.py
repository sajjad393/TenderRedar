#!/usr/bin/env python3
"""A minimal SMTP sink for local verification.

Speaks just enough ESMTP to accept a message and write it to disk, and rejects a
configured address with 550 so the bounce/suppression path can be exercised for
real. Not a mail server: no queue, no delivery, no AUTH.
"""
import os
import socket
import sys
import threading
import time

OUT = os.environ.get("SMTP_SINK_DIR", "/tmp/maildrop")
REJECT = [a.strip() for a in os.environ.get("SMTP_SINK_REJECT", "").split(",") if a.strip()]
PORT = int(os.environ.get("SMTP_SINK_PORT", "1025"))
os.makedirs(OUT, exist_ok=True)


def handle(conn, addr):
    f = conn.makefile("rwb", buffering=0)

    def send(line):
        f.write((line + "\r\n").encode())

    try:
        send("220 sink ESMTP ready")
        rcpt = None
        while True:
            raw = f.readline()
            if not raw:
                return
            line = raw.decode(errors="replace").rstrip("\r\n")
            upper = line.upper()

            if upper.startswith("EHLO") or upper.startswith("HELO"):
                send("250-sink")
                send("250 SIZE 26214400")
            elif upper.startswith("MAIL FROM"):
                rcpt = None
                send("250 2.1.0 ok")
            elif upper.startswith("RCPT TO"):
                candidate = line.split(":", 1)[1].strip().strip("<>")
                if any(r.lower() in candidate.lower() for r in REJECT):
                    send("550 5.1.1 no such user here")
                    continue
                rcpt = candidate
                send("250 2.1.5 ok")
            elif upper == "DATA":
                if not rcpt:
                    send("503 5.5.1 need RCPT first")
                    continue
                send("354 end with . on a line by itself")
                chunks = []
                while True:
                    data = f.readline()
                    if not data:
                        return
                    if data in (b".\r\n", b".\n"):
                        break
                    chunks.append(data)
                body = b"".join(chunks)
                name = "%s-%s.eml" % (int(time.time() * 1000), rcpt.replace("@", "_at_"))
                with open(os.path.join(OUT, name), "wb") as out:
                    out.write(body)
                print("accepted for %s -> %s" % (rcpt, name), flush=True)
                send("250 2.0.0 queued as %s" % name)
            elif upper == "RSET":
                rcpt = None
                send("250 ok")
            elif upper == "NOOP":
                send("250 ok")
            elif upper == "QUIT":
                send("221 bye")
                return
            elif upper.startswith("AUTH"):
                send("503 5.5.1 no auth here")
            else:
                send("502 5.5.2 not implemented")
    except Exception as exc:  # noqa: BLE001 - a sink must never crash the test run
        print("sink error: %r" % (exc,), file=sys.stderr, flush=True)
    finally:
        try:
            conn.close()
        except Exception:  # noqa: BLE001
            pass


def main():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("0.0.0.0", PORT))
    srv.listen(16)
    print("smtp sink listening on :%d, writing to %s, rejecting %s"
          % (PORT, OUT, REJECT or "nobody"), flush=True)
    while True:
        conn, addr = srv.accept()
        threading.Thread(target=handle, args=(conn, addr), daemon=True).start()


if __name__ == "__main__":
    main()
