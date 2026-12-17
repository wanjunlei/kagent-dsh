#!/usr/bin/env python3
"""Deterministic ACP peer for transport/cancellation tests, never a model backend."""
import json, os, pathlib, sys, uuid
if '--version' in sys.argv:
    print('0.2.1-rc.5')
    raise SystemExit()
home = pathlib.Path(os.environ['DSH_HOME'])
home.mkdir(parents=True, exist_ok=True)
pending = None
permission = None
cancel_error = False
def emit(value):
    print(json.dumps({'jsonrpc': '2.0', **value}), flush=True)
def reply(i, result):
    emit({'id': i, 'result': result})
def update(s, u):
    emit({'method': 'session/update', 'params': {'sessionId': s, 'update': u}})
def text(s, value):
    update(s, {'sessionUpdate': 'agent_message_chunk', 'content': {'type': 'text', 'text': value}})
for line in sys.stdin:
    frame = json.loads(line)
    method, p, i = frame.get('method'), frame.get('params', {}), frame.get('id')
    if not method:
        if permission and i == 999:
            s, rid = permission
            text(s, frame['result']['outcome'].get('optionId', 'cancelled'))
            reply(rid, {'stopReason': 'end_turn'})
            permission = None
        continue
    if method == 'initialize':
        reply(i, {'protocolVersion': 1, 'agentCapabilities': {'sessionCapabilities': {'resume': {}, 'close': {}}}})
    elif method == 'session/new':
        s = str(uuid.uuid4())
        (home / s).write_text('saved')
        reply(i, {'sessionId': s})
    elif method == 'session/resume':
        if not (home / p['sessionId']).exists():
            emit({'id': i, 'error': {'code': -32602, 'message': 'No saved session'}})
        else:
            reply(i, {})
    elif method == 'session/close':
        reply(i, {})
    elif method == 'session/cancel':
        if pending:
            if cancel_error:
                emit({'id': pending, 'error': {'code': -32603, 'message': 'Input may still be queued'}})
            else:
                reply(pending, {'stopReason': 'cancelled'})
            pending = None
    elif method == 'session/prompt':
        s = p['sessionId']
        prompt = p['prompt'][0]['text']
        if prompt in ('slow', 'cancel-error'):
            cancel_error = prompt == 'cancel-error'
            text(s, 'started')
            pending = i
        elif prompt == 'permission':
            permission = (s, i)
            emit({'id': 999, 'method': 'session/request_permission', 'params': {
                'sessionId': s, 'options': [{'kind': 'allow_once', 'optionId': 'yes'}, {'kind': 'reject_once', 'optionId': 'no'}]}})
        elif prompt == 'ambiguous-error':
            emit({'id': i, 'error': {'code': -32603, 'message': 'Input may still be queued'}})
        else:
            update(s, {'sessionUpdate': 'agent_thought_chunk', 'content': {'type': 'text', 'text': 'private thought'}})
            text(s, 'hello ')
            update(s, {'sessionUpdate': 'tool_call', 'toolCallId': 'tool-1', 'title': 'Read file', 'status': 'in_progress', 'rawInput': {'path': 'test.txt'}})
            update(s, {'sessionUpdate': 'tool_call_update', 'toolCallId': 'tool-1', 'status': 'completed', 'rawOutput': {'text': 'data'}})
            text(s, 'world')
            reply(i, {'stopReason': 'end_turn'})
