"""Minimal ACP v1 client for observing another agent's turn policy.

Usage:
  prior_art_client.py LOG_PREFIX CWD CAPS_JSON PROMPT LINGER [CANCEL_AFTER] -- AGENT_CMD...

- Spawns AGENT_CMD, sends initialize with clientCapabilities CAPS_JSON, session/new in CWD
  and one session/prompt, and allows every session/request_permission (allow_once).
- CANCEL_AFTER (seconds, optional) sends session/cancel that long after the prompt was sent.
- With PROMPT2 and PROMPT2_AFTER set in the environment, it sends PROMPT2 as a second
  session/prompt that many seconds after the first, whether or not the first has answered.
- With CANCEL_AT set in the environment, it sends session/cancel that many seconds after the
  first prompt was sent, whether or not the prompt has answered (cancel during background work).
- With TIME_FROM_ANSWER set, CANCEL_AT and PROMPT2_AFTER count from the first prompt's answer
  instead of from when it was sent.
- With LOAD_SESSION set in the environment, it sends session/load for that session ID
  instead of session/new and the prompt (PROMPT is then ignored).
- After the prompt responses it stays connected LINGER seconds, then closes stdin.
- Writes LOG_PREFIX.in (client to agent) and LOG_PREFIX.out (agent to client): one JSON
  line per message, {"t": unix seconds, "msg": ...}, the format of traces/paseo and traces/acpx.
"""
import json, os, subprocess, sys, threading, time

sep = sys.argv.index("--")
prefix, cwd, caps, prompt, linger = sys.argv[1:6]
cancel_after = float(sys.argv[6]) if sep > 6 else None
cmd = sys.argv[sep + 1:]

p = subprocess.Popen(cmd, cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                     stderr=open(prefix + ".stderr", "w"), text=True, bufsize=1)
log_in, log_out = open(prefix + ".in", "w"), open(prefix + ".out", "w")
lock = threading.Lock()
pending, nid = {}, [0]


def record(f, obj):
    with lock:
        f.write(json.dumps({"t": time.time(), "msg": obj}) + "\n")
        f.flush()


def send(obj):
    record(log_in, obj)
    p.stdin.write(json.dumps(obj) + "\n")
    p.stdin.flush()


def request(method, params):
    nid[0] += 1
    slot = [threading.Event(), None]
    pending[nid[0]] = slot
    send({"jsonrpc": "2.0", "id": nid[0], "method": method, "params": params})
    return slot


def reader():
    for line in p.stdout:
        try:
            msg = json.loads(line)
        except ValueError:
            continue
        record(log_out, msg)
        if "method" in msg and "id" in msg:
            if msg["method"] == "session/request_permission":
                opts = msg["params"]["options"]
                allow = next((o for o in opts if o["kind"] == "allow_once"), opts[0])
                send({"jsonrpc": "2.0", "id": msg["id"],
                      "result": {"outcome": {"outcome": "selected", "optionId": allow["optionId"]}}})
            else:
                send({"jsonrpc": "2.0", "id": msg["id"],
                      "error": {"code": -32601, "message": "not supported"}})
        elif "id" in msg and msg["id"] in pending:
            pending[msg["id"]][1] = msg
            pending[msg["id"]][0].set()


threading.Thread(target=reader, daemon=True).start()
r = request("initialize", {"protocolVersion": 1, "clientCapabilities": json.loads(caps)})
r[0].wait(120)
if os.environ.get("LOAD_SESSION"):
    r = request("session/load", {"sessionId": os.environ["LOAD_SESSION"], "cwd": cwd, "mcpServers": []})
    r[0].wait(300)
    time.sleep(float(linger))
    p.stdin.close()
    try:
        p.wait(30)
    except subprocess.TimeoutExpired:
        p.kill()
    sys.exit(0)
r = request("session/new", {"cwd": cwd, "mcpServers": []})
r[0].wait(300)
sid = r[1]["result"]["sessionId"]
r = request("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": prompt}]})
if cancel_after is not None:
    def cancel():
        time.sleep(cancel_after)
        if not r[0].is_set():
            send({"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": sid}})
    threading.Thread(target=cancel, daemon=True).start()
if os.environ.get("CANCEL_AT"):
    def cancel_at():
        if os.environ.get("TIME_FROM_ANSWER"):
            r[0].wait(1800)
        time.sleep(float(os.environ["CANCEL_AT"]))
        send({"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": sid}})
    threading.Thread(target=cancel_at, daemon=True).start()
second = None
if os.environ.get("PROMPT2"):
    if os.environ.get("TIME_FROM_ANSWER"):
        r[0].wait(1800)
    time.sleep(float(os.environ.get("PROMPT2_AFTER", "0")))
    second = request("session/prompt", {"sessionId": sid,
                                         "prompt": [{"type": "text", "text": os.environ["PROMPT2"]}]})
r[0].wait(1800)
if second is not None:
    second[0].wait(1800)
time.sleep(float(linger))
p.stdin.close()
try:
    p.wait(30)
except subprocess.TimeoutExpired:
    p.kill()
