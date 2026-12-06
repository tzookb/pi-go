"""Minimal SDK for pi-go process extensions (protocol v1, see PROTOCOL.md). Stdlib only.

    from gopi_extension import Extension

    ext = Extension("hello")

    @ext.tool("greet", "Greet someone", {"type": "object", "properties": {"name": {"type": "string"}}, "required": ["name"]})
    def greet(args, call):
        return f"Hello, {args['name']}!"

    @ext.on("tool_call")
    def gate(event):
        if event["toolName"] == "bash" and "rm -rf" in event["input"].get("command", ""):
            return {"block": True, "reason": "no rm -rf"}

    @ext.command("hi", "Say hi")
    def hi(args):
        ext.notify("hi " + args)

    ext.run()

Handlers run on worker threads, so they may call host methods (ext.confirm, ext.send_message, ...)
which block until the host answers. Never print to stdout: it carries the protocol. Use
ext.log() or stderr.
"""

import json
import sys
import threading
import traceback
from concurrent.futures import Future, ThreadPoolExecutor

PROTOCOL_VERSION = 1


class HostError(Exception):
    def __init__(self, code, message):
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message


class ToolCall:
    """Passed to tool handlers: id, cancellation flag and streaming updates."""

    def __init__(self, ext, call_id):
        self._ext = ext
        self.id = call_id
        self.cancelled = threading.Event()

    def update(self, text, details=None):
        self._ext._notify("tool/update", {"toolCallId": self.id, "text": text, "details": details})


class Extension:
    def __init__(self, name):
        self.name = name
        self.cwd = None
        self._tools = {}
        self._tool_defs = []
        self._commands = {}
        self._command_defs = []
        self._flags = []
        self._events = {}
        self._pending = {}
        self._next_id = 0
        self._lock = threading.Lock()
        self._write_lock = threading.Lock()
        self._pool = ThreadPoolExecutor(max_workers=16)
        self._ordered = ThreadPoolExecutor(max_workers=1)  # notifications, in order
        self._inflight = {}  # request id -> ToolCall (for cancellation)
        self._out = sys.stdout
        sys.stdout = sys.stderr  # stray prints must not corrupt the protocol

    # --- registration -----------------------------------------------------------------

    def tool(self, name, description, parameters=None, prompt_snippet="", guidelines=None, label=""):
        def deco(fn):
            self._tools[name] = fn
            self._tool_defs.append({
                "name": name, "label": label or name, "description": description,
                "parameters": parameters or {"type": "object", "properties": {}},
                "promptSnippet": prompt_snippet, "promptGuidelines": guidelines or [],
            })
            return fn
        return deco

    def command(self, name, description=""):
        def deco(fn):
            self._commands[name] = fn
            self._command_defs.append({"name": name, "description": description})
            return fn
        return deco

    def flag(self, name, type="bool", default=None, description=""):
        self._flags.append({"name": name, "type": type, "default": default, "description": description})

    def on(self, event):
        def deco(fn):
            self._events.setdefault(event, []).append(fn)
            return fn
        return deco

    # --- host API -----------------------------------------------------------------------

    def call(self, method, params=None, timeout=None):
        with self._lock:
            self._next_id += 1
            rid = self._next_id
            fut = Future()
            self._pending[rid] = fut
        self._send({"jsonrpc": "2.0", "id": rid, "method": method, "params": params or {}})
        return fut.result(timeout)

    def notify(self, message, level="info"):
        self.call("ui/notify", {"message": message, "level": level})

    def confirm(self, title, message=""):
        """Returns False when there is no UI."""
        try:
            return self.call("ui/confirm", {"title": title, "message": message})["confirmed"]
        except HostError:
            return False

    def input(self, title, placeholder=""):
        return self.call("ui/input", {"title": title, "placeholder": placeholder})["value"]

    def select(self, title, options):
        return self.call("ui/select", {"title": title, "options": options})["value"]

    def set_status(self, key, text):
        self.call("ui/setStatus", {"key": key, "text": text})

    def send_message(self, custom_type, content="", display=True, details=None, deliver_as=None, trigger_turn=False):
        p = {"customType": custom_type, "content": content, "display": display, "details": details,
             "triggerTurn": trigger_turn}
        if deliver_as:
            p["deliverAs"] = deliver_as
        self.call("session/sendMessage", p)

    def send_user_message(self, text, deliver_as=None):
        self.call("session/sendUserMessage", {"text": text, "deliverAs": deliver_as or ""})

    def get_flag(self, name):
        return self.call("session/getFlag", {"name": name})["value"]

    def get_active_tools(self):
        return self.call("session/getActiveTools")["tools"]

    def set_active_tools(self, names):
        self.call("session/setActiveTools", {"tools": names})

    def get_messages(self):
        return self.call("session/getMessages")["messages"]

    def log(self, message, level="info"):
        self._notify("log", {"level": level, "message": message})

    # --- protocol -----------------------------------------------------------------------

    def _send(self, msg):
        data = json.dumps(msg, default=str)
        with self._write_lock:
            self._out.write(data + "\n")
            self._out.flush()

    def _notify(self, method, params):
        self._send({"jsonrpc": "2.0", "method": method, "params": params})

    def _respond(self, rid, result=None, error=None):
        msg = {"jsonrpc": "2.0", "id": rid}
        if error is not None:
            msg["error"] = {"code": -32603, "message": error}
        else:
            msg["result"] = result
        self._send(msg)

    def _handle(self, msg):
        method, params, rid = msg["method"], msg.get("params") or {}, msg.get("id")
        try:
            if method == "initialize":
                self.cwd = params.get("cwd")
                result = {"name": self.name, "tools": self._tool_defs, "commands": self._command_defs,
                          "flags": self._flags, "events": sorted(self._events)}
            elif method == "event":
                result = None
                for fn in self._events.get(params.get("type"), []):
                    r = fn(params)
                    if r is not None:
                        result = r
                        if params.get("type") in ("tool_call",) and r.get("block"):
                            break
                        if params.get("type") == "input" and r.get("action") == "handled":
                            break
                        if params.get("type") == "input" and r.get("action") == "transform":
                            params["text"] = r["text"]
                        if params.get("type") == "tool_call" and "input" in r:
                            params["input"] = r["input"]
            elif method == "tool/execute":
                call = ToolCall(self, params["toolCallId"])
                self._inflight[rid] = call
                try:
                    out = self._tools[params["name"]](params.get("args") or {}, call)
                finally:
                    self._inflight.pop(rid, None)
                result = {"text": out} if isinstance(out, str) else out
            elif method == "command/execute":
                self._commands[params["name"]](params.get("args", ""))
                result = None
            else:
                raise KeyError("unknown method " + method)
            if rid is not None:
                self._respond(rid, result)
        except Exception as e:  # report to host, keep running
            traceback.print_exc(file=sys.stderr)
            if rid is not None:
                self._respond(rid, error=str(e))

    def run(self):
        for line in sys.stdin:
            line = line.strip()
            if not line:
                continue
            msg = json.loads(line)
            if "method" in msg:
                if msg["method"] == "shutdown":
                    break
                if msg["method"] == "$/cancelRequest":
                    call = self._inflight.get(msg["params"]["id"])
                    if call:
                        call.cancelled.set()
                    continue
                if "id" in msg:
                    self._pool.submit(self._handle, msg)
                else:
                    self._ordered.submit(self._handle, msg)  # observational events
            else:
                fut = self._pending.pop(msg.get("id"), None)
                if fut is None:
                    continue
                if "error" in msg:
                    fut.set_exception(HostError(msg["error"].get("code"), msg["error"].get("message")))
                else:
                    fut.set_result(msg.get("result"))
        self._ordered.shutdown(wait=False, cancel_futures=True)
        self._pool.shutdown(wait=False, cancel_futures=True)
