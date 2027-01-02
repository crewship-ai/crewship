#!/usr/bin/env python3
"""Exercise real streaming, chat queue and reload across a fixture crew image rebuild."""

import argparse
from datetime import datetime
import json
import os
import re
from pathlib import Path
import secrets
import sys
import time
from urllib.parse import parse_qs, quote, urlencode, urlsplit

def allowed_origin(url, configured_hosts):
    # Match the entire authority before passing the URL to the browser. This
    # excludes credentials, wildcard hosts, alternate delimiters and paths.
    if re.fullmatch(r"https?://(?:localhost|127\.0\.0\.1)(?::[0-9]{1,5})?/?", url):
        try:
            return urlsplit(url).port != 0
        except ValueError:
            return False
    label = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
    match = re.fullmatch(rf"https://({label}(?:\.{label})*)/?", url)
    return bool(match and match[1] in {host.strip() for host in configured_hosts.split(",")})

BUSY_BUILD = {"pending", "running"}
CHAT_SOCKET = "/ws"


def sign_in(browser, base_url, workspace):
    # Let the form and CSRF flow run normally, but only release fixture
    # credentials in the trusted callback request. A redirected page, form or
    # delayed script can only read the one-use markers typed into the DOM.
    context = browser.new_context(viewport={"width": 1440, "height": 900}, locale="en-US",
                                  service_workers="block")
    context.add_init_script(
        f"localStorage.setItem('crewship.workspaceId', {json.dumps(workspace)})"
    )
    page = context.new_page()
    origin = urlsplit(base_url)
    port = origin.port or (443 if origin.scheme == "https" else 80)

    def same_origin(url):
        actual = urlsplit(url)
        return (actual.scheme == origin.scheme and actual.hostname == origin.hostname
                and (actual.port or (443 if actual.scheme == "https" else 80)) == port
                and actual.username is None and actual.password is None)

    marker = secrets.token_hex(16)
    email = f"probe-{marker}@example.invalid"
    callback = "/api/auth/callback/credentials"
    authenticated = False

    def submit(route):
        nonlocal authenticated
        request = route.request
        if (authenticated or request.method != "POST" or request.redirected_from
                or request.frame != page.main_frame or not same_origin(request.frame.url)
                or not same_origin(request.url) or urlsplit(request.url).path != callback):
            return route.abort()
        payload = request.post_data_json
        if not isinstance(payload, dict) or payload.get("email") != email or payload.get("password") != marker:
            return route.abort()
        payload.update(email=os.environ["E2E_EMAIL"], password=os.environ["E2E_PASSWORD"])
        # APIRequestContext shares the browser's cookie jar. A redirect must
        # never forward the POST or present a successful login to the caller.
        response = route.fetch(url=f"{base_url}{callback}", post_data=payload, max_redirects=0)
        try:
            if 300 <= response.status < 400:
                return route.abort()
            authenticated = response.ok
            return route.fulfill(response=response)
        finally:
            response.dispose()

    context.route("**" + callback, submit)
    try:
        page.goto(f"{base_url}/login")
        if not same_origin(page.url):
            raise AssertionError("Login navigation left the fixture origin")
        button = page.locator('button[type="submit"]')
        action = button.evaluate("(button) => button.hasAttribute('formaction') ? button.formAction : button.form.action")
        if not same_origin(action):
            raise AssertionError("Login form targets another origin")
        page.locator("#email").fill(email)
        page.locator("#password").fill(marker)
        button.click()
        page.wait_for_url(lambda url: urlsplit(url).path.rstrip("/") != "/login", timeout=30_000)
        if not authenticated or not same_origin(page.url):
            raise AssertionError("Login did not complete on the fixture origin")
        context.unroute("**" + callback, submit)
        return page
    except Exception:
        context.close()
        raise


def api(page, workspace, path, *, method="GET", expected=200, **query):
    query["workspace_id"] = workspace
    response = page.evaluate(
        """async ({url, method}) => {
            const response = await fetch(url, { method, cache: "no-store", signal: AbortSignal.timeout(6000) });
            return { status: response.status, body: await response.json().catch(() => null) };
        }""",
        {"url": f"/api/v1/{path}?{urlencode(query)}", "method": method},
    )
    if response["status"] != expected:
        raise AssertionError(f"{method} {path}: expected HTTP {expected}, got {response['status']}")
    return response["body"]


def wait_for(page, seconds, description, probe):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        result = probe()
        if result:
            return result
        # The condition is observed on the real server, with bounded polling.
        page.wait_for_timeout(350)
    raise AssertionError(f"Timed out waiting for {description}")


def verify_reopened_thread(page, first_question, first_answer, second_question, second_answer):
    from playwright.sync_api import expect

    thread = page.get_by_test_id("v5-thread")
    expect(thread).to_be_visible(timeout=30_000)
    users = thread.locator('[data-role="user"]')
    answers = thread.locator('[data-role="assistant"]')
    # The virtual thread reopens at the latest exchange and mounts earlier rows
    # only after the person scrolls to them.
    expect(users.filter(has_text=second_question)).to_have_count(1)
    expect(answers.filter(has_text=second_answer)).to_have_count(1)
    scroller = thread.locator("> div").first
    scroller.focus()
    scroller.press("Home")
    expect(users.filter(has_text=first_question)).to_have_count(1)
    expect(answers.filter(has_text=first_answer)).to_have_count(1)
    expect(page.get_by_test_id("v5-queue-item")).to_have_count(0)


def run(browser, options, report):
    from playwright.sync_api import expect

    base_url, workspace = options.base_url, options.workspace
    crew = quote(options.crew, safe="")
    session_suffix = secrets.token_hex(4).upper()
    prefix = f"BEGIN-{session_suffix}"
    first_answer = f"END-{session_suffix}"
    second_answer = f"NEXT-{session_suffix}"
    first_question = (
        f"Write exactly {prefix} on a line by itself first. Then write a long glossary of "
        "exactly 90 numbered, single-sentence definitions of ordinary kitchen utensils "
        f"and cooking terms, about 12 words per line. End with exactly {first_answer} on "
        "a line by itself. Use plain text. Do not use any tools."
    )
    second_question = f"Reply with only {second_answer}. Do not use any tools."
    draft = f"Unsent draft {session_suffix}"
    started = time.monotonic()

    def checkpoint(name):
        report["step"] = name
        report["seconds"][name] = round(time.monotonic() - started, 3)

    checkpoint("login")
    page = sign_in(browser, base_url, workspace)
    agents = api(page, workspace, "agents", crew_id=options.crew, q=options.agent)
    if not any(row["slug"] == options.agent and row["crew_id"] == options.crew for row in agents):
        raise AssertionError("The chosen agent does not belong to the fixture crew")
    before_build = api(page, workspace, f"crews/{crew}/provision")
    if before_build["status"] in BUSY_BUILD:
        raise AssertionError("The fixture crew already has a build in progress")

    sockets = []
    recovered_states = []

    def observe_socket(socket):
        if urlsplit(socket.url).path != CHAT_SOCKET:
            return
        sockets.append(socket)

        def observe_frame(value):
            try:
                frame = json.loads(value)
            except (ValueError, TypeError):
                return
            if (isinstance(frame, dict) and frame.get("type") == "run_state"
                    and frame.get("channel") == f"session:{session}"):
                recovered_states.append((socket, frame["payload"]["status"]))

        socket.on("framereceived", observe_frame)

    session = None
    page.on("websocket", observe_socket)
    page.goto(f"{base_url}/chat?{urlencode({'new': 1, 'agent': options.agent, 'chat_v5': 1})}")
    form = page.locator("main[aria-labelledby=v5-new-chat-greeting]")
    form.get_by_role("textbox").first.fill(first_question)
    checkpoint("first_send")
    form.get_by_role("button", name="Send", exact=True).click()
    page.wait_for_url(lambda url: bool(parse_qs(urlsplit(url).query).get("session")), timeout=30_000)
    address = page.url
    session = parse_qs(urlsplit(address).query)["session"][0]
    history_path = f"chats/{quote(session, safe='')}/messages"

    thread = page.get_by_test_id("v5-thread")
    assistant = thread.locator('[data-role="assistant"]')
    stop = page.get_by_role("button", name="Stop", exact=True)
    box = page.get_by_test_id("v5-composer").get_by_role("textbox").first
    expect(assistant.filter(has_text=prefix)).to_be_visible(timeout=120_000)
    expect(stop).to_be_visible()
    checkpoint("stream_started")
    box.fill(second_question)
    expect(box).to_have_value(second_question)

    running = api(page, workspace, history_path)["run_state"]
    if running["status"] != "running" or not running.get("run_id"):
        raise AssertionError("The first answer finished before the rebuild overlap")
    checkpoint("rebuild_requested")
    api(page, workspace, f"crews/{crew}/rebuild", method="POST", expected=202)

    def running_build():
        status = api(page, workspace, f"crews/{crew}/provision")
        if status["status"] in {"completed", "failed"} and status.get("started_at") != before_build.get("started_at"):
            raise AssertionError(f"Build became {status['status']} before the overlap could be observed")
        if status["status"] == "running":
            return status
        return None

    build = wait_for(page, 5, "running image rebuild", running_build)
    report["build_started_at"] = build["started_at"]
    expect(stop).to_be_visible(timeout=2_000)
    expect(assistant.filter(has_text=first_answer)).to_have_count(0)
    checkpoint("build_and_stream_overlap")
    expect(box).to_have_value(second_question)
    box.press("Enter")
    expect(page.get_by_test_id("v5-queue-item").filter(has_text=second_question)).to_have_attribute("data-state", "queued", timeout=5_000)
    checkpoint("follow_up_queued")
    box.fill(draft)
    expect(box).to_have_value(draft)

    # Real browser navigation reconnects to the product socket. No REST or WS responses are mocked.
    initial_socket_count = len(sockets)
    if not initial_socket_count:
        raise AssertionError("No chat WebSocket was observed before reload")
    before_reload = api(page, workspace, history_path)["run_state"]
    if before_reload["status"] != "running" or before_reload.get("run_id") != running["run_id"]:
        raise AssertionError("The first run was no longer active before reload")
    checkpoint("reload")
    page.reload(wait_until="domcontentloaded")
    expect(box).to_have_value(draft, timeout=30_000)
    new_state = wait_for(
        page, 20, "the chat run state on a new WebSocket",
        lambda: next((state for socket, state in recovered_states if socket in sockets[initial_socket_count:]), None),
    )
    report["reconnected_run_state"] = new_state
    checkpoint("draft_and_socket_recovered")

    def completed_exchange():
        history = api(page, workspace, history_path)
        turns = [msg for msg in history["messages"] if msg["role"] in {"user", "assistant"}]
        marked = [msg for msg in turns if msg["role"] == "assistant" and second_answer in msg["content"]]
        state = history["run_state"]
        if state["status"] == "interrupted":
            raise AssertionError("The live chat reports an interrupted run")
        if not marked or state["status"] != "completed":
            return None
        if not state.get("run_id") or state["run_id"] == running["run_id"]:
            raise AssertionError("The follow-up did not complete as a distinct run")
        if len(turns) != 4 or [msg["role"] for msg in turns] != ["user", "assistant", "user", "assistant"]:
            raise AssertionError("The durable conversation did not contain exactly two ordered exchanges")
        if turns[0]["content"] != first_question or turns[2]["content"] != second_question:
            raise AssertionError("A submitted message changed or was reordered")
        if prefix not in turns[1]["content"] or first_answer not in turns[1]["content"]:
            raise AssertionError("The long answer was truncated or lost")
        if turns[3]["content"].strip() != second_answer:
            raise AssertionError("The second answer did not belong to the queued follow-up")
        if draft in "".join(msg.get("content") or "" for msg in history["messages"]):
            raise AssertionError("The unsent draft appears in the durable history")
        return [msg["id"] for msg in turns]

    ids = wait_for(page, options.timeout, "both persisted exchanges", completed_exchange)
    if not all(ids) or len(set(ids)) != 4:
        raise AssertionError("Durable messages lack distinct stable IDs")
    expect(page.get_by_test_id("v5-queue-item")).to_have_count(0)
    checkpoint("answers_persisted")

    def finished_build():
        state = api(page, workspace, f"crews/{crew}/provision")
        if state.get("started_at") != build["started_at"]:
            raise AssertionError("Another build replaced the one started by the probe")
        if state["status"] == "failed":
            raise AssertionError("The overlapping crew rebuild failed")
        return state if state["status"] == "completed" else None

    completed_build = wait_for(page, options.timeout, "the same rebuild to complete", finished_build)
    report["build_wall_seconds"] = (
        datetime.fromisoformat(completed_build["completed_at"]) - datetime.fromisoformat(build["started_at"])
    ).total_seconds()
    checkpoint("rebuild_complete")

    # A fresh sign-in tests the server record without this browser's draft or cached history.
    page.context.close()
    page = sign_in(browser, base_url, workspace)
    agent = quote(options.agent, safe="")
    chat_query = urlencode({"session": session, "chat_v5": 1})
    page.goto(f"{base_url}/chat/{agent}?{chat_query}")
    if completed_exchange() != ids:
        raise AssertionError("Reopened history differs from the original durable record")
    verify_reopened_thread(page, first_question, first_answer, second_question, second_answer)
    checkpoint("fresh_sign_in_reopened")


def main():
    from playwright.sync_api import sync_playwright

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", type=str, required=True)
    parser.add_argument("--workspace", required=True, help="Workspace ID of the dedicated test fixture")
    parser.add_argument("--crew", required=True, help="Crew ID of the dedicated test fixture")
    parser.add_argument("--agent", required=True, help="Agent slug in the test crew")
    parser.add_argument("--report", type=Path, required=True, help="Path for a timing-only JSON receipt")
    parser.add_argument("--timeout", type=int, default=240, help="Seconds allowed for build and answer completion")
    options = parser.parse_args()
    if not allowed_origin(options.base_url, os.environ.get("CREWSHIP_E2E_DEV_HOSTS", "")):
        parser.error("--base-url must name a Crewship dev slot or a local disposable instance")
    base = urlsplit(options.base_url)
    options.base_url = options.base_url.rstrip("/")
    if not os.environ.get("E2E_EMAIL") or not os.environ.get("E2E_PASSWORD"):
        parser.error("E2E_EMAIL and E2E_PASSWORD must name an authorized fixture account")
    if options.timeout <= 0:
        parser.error("--timeout must be positive")

    report = {"step": "launch", "seconds": {}, "target": base.hostname, "status": "failed"}
    try:
        with sync_playwright() as playwright:
            browser = playwright.chromium.launch()
            try:
                run(browser, options, report)
                report["status"] = "passed"
            finally:
                browser.close()
    except Exception as error:
        # Keep browser transcripts, credentials and response bodies out of the report.
        report["error"] = str(error) if type(error) is AssertionError else type(error).__name__
        print(f"Chat rebuild probe failed at {report['step']}: {report['error']}", file=sys.stderr)
    finally:
        options.report.write_text(json.dumps(report, indent=2) + "\n")
    return 0 if report["status"] == "passed" else 1


if __name__ == "__main__":
    sys.exit(main())
