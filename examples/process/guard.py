#!/usr/bin/env python3
"""Example pi-go process extension in Python.

Shows: a tool with streaming updates, a tool_call gate with UI confirmation, an input
transform, a command, a flag, and observational events driving a status line.

    gopi -e examples/process/guard.py
"""
import os
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python"))
from gopi_extension import Extension  # noqa: E402

ext = Extension("guard")
ext.flag("guard-strict", "bool", False, "block git push instead of asking")
turns = {"n": 0}


@ext.tool(
    "count_words",
    "Count words in a text file",
    {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]},
    prompt_snippet="Count words in a file",
)
def count_words(args, call):
    path = os.path.join(ext.cwd or ".", args["path"])
    total = 0
    with open(path, encoding="utf-8", errors="replace") as f:
        for i, line in enumerate(f):
            total += len(line.split())
            if i % 1000 == 0:
                call.update(f"{total} words so far...")
            if call.cancelled.is_set():
                raise RuntimeError("cancelled")
    return {"text": f"{args['path']}: {total} words", "details": {"words": total}}


@ext.on("tool_call")
def gate_push(event):
    if event["toolName"] != "bash":
        return None
    cmd = event["input"].get("command", "")
    if "git push" not in cmd:
        return None
    if ext.get_flag("guard-strict"):
        return {"block": True, "reason": "git push is blocked (--guard-strict)"}
    if not ext.confirm("Allow git push?", cmd):
        return {"block": True, "reason": "User declined git push"}
    return None


@ext.on("input")
def expand(event):
    # "?? question" -> ask for a short answer
    if event["text"].startswith("?? "):
        return {"action": "transform", "text": event["text"][3:] + "\n\nAnswer in one sentence."}
    return None


@ext.on("turn_start")
def on_turn(event):
    turns["n"] += 1
    ext.set_status("guard", f"turn {turns['n']}")


@ext.command("guard", "Show guard status")
def status(args):
    ext.notify(f"guard: {turns['n']} turns so far, strict={ext.get_flag('guard-strict')}")


if __name__ == "__main__":
    ext.run()
