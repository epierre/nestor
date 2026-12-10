// @vitest-environment jsdom
import fs from "node:fs";
import path from "node:path";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { mountApp } from "./app";

type MockResponseSpec = {
  status: number;
  body?: unknown;
};

function makeFetchMock(
  routes: Array<{
    method: string;
    pathPrefix: string;
    handler: (url: string, init?: RequestInit) => MockResponseSpec;
  }>,
): typeof fetch {
  return vi.fn(async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const url = typeof input === "string" ? input : input.toString();
    const method = (init?.method ?? "GET").toUpperCase();
    for (const r of routes) {
      if (r.method === method && url.startsWith(r.pathPrefix)) {
        const res = r.handler(url, init);
        return new Response(res.body !== undefined ? JSON.stringify(res.body) : "", {
          status: res.status,
          headers: { "Content-Type": "application/json" },
        });
      }
    }
    return new Response(JSON.stringify({ error: { code: "not_found", message: "not found" } }), {
      status: 404,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;
}

async function flushAsync(): Promise<void> {
  await Promise.resolve();
  await Promise.resolve();
  await new Promise((r) => setTimeout(r, 0));
}

describe("Nestor conversation UI", () => {
  beforeEach(() => {
    window.location.hash = "";
    document.body.replaceChildren();
  });

  it("TestWebAuthLoginMeLogout", async () => {
    document.body.replaceChildren();
    const root = document.createElement("div");
    document.body.append(root);

    let signedIn = false;
    let loginAttempt = 0;
    const fetchCalls: Array<{ url: string; method: string; headers: HeadersInit | undefined; credentials: RequestCredentials | undefined; body: string }> = [];

    const mockFetch = makeFetchMock([
      {
        method: "GET",
        pathPrefix: "/api/auth/me",
        handler: () =>
          signedIn
            ? { status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } }
            : { status: 401, body: { error: { code: "unauthorized", message: "authentication required" } } },
      },
      {
        method: "POST",
        pathPrefix: "/api/auth/login",
        handler: (url, init) => {
          fetchCalls.push({
            url,
            method: "POST",
            headers: init?.headers,
            credentials: init?.credentials,
            body: String(init?.body ?? ""),
          });
          loginAttempt++;
          if (loginAttempt === 1) {
            return { status: 401, body: { error: { code: "invalid_credentials", message: "invalid login name or password" } } };
          }
          signedIn = true;
          return { status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } };
        },
      },
      {
        method: "POST",
        pathPrefix: "/api/auth/logout",
        handler: (url, init) => {
          fetchCalls.push({
            url,
            method: "POST",
            headers: init?.headers,
            credentials: init?.credentials,
            body: String(init?.body ?? ""),
          });
          signedIn = false;
          return { status: 200, body: { ok: true } };
        },
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations",
        handler: () => ({ status: 200, body: { conversations: [], next_cursor: "" } }),
      },
    ]);

    await mountApp(root, mockFetch);

    // 1. Login form shown after initial 401 on /api/auth/me.
    const form = root.querySelector("form") as HTMLFormElement;
    expect(form).not.toBeNull();
    const loginInput = form.querySelector('input[name="login_name"]') as HTMLInputElement;
    const passInput = form.querySelector('input[name="password"]') as HTMLInputElement;

    // 2. First attempt fails -> inline error shown.
    loginInput.value = "ana";
    passInput.value = "wrong-password-123";
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushAsync();
    expect(root.textContent).toContain("invalid login name or password");
    expect(root.querySelector("form")).not.toBeNull();

    // 3. Second attempt succeeds -> shows Ana, Sign out button, and empty conversation message.
    passInput.value = "correct-password-123";
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await flushAsync();

    expect(root.querySelector("form")).toBeNull();
    expect(root.textContent).toContain("Ana");
    expect(root.textContent).toContain("No conversations yet");
    expect(root.textContent).toContain("New conversation");

    // Verify credentials and Content-Type on login POST.
    expect(fetchCalls[0]?.credentials).toBe("same-origin");
    expect(new Headers(fetchCalls[0]?.headers).get("Content-Type")).toBe("application/json");

    // 4. Sign out returns to login form.
    const signOutBtn = Array.from(root.querySelectorAll("button")).find((b) => b.textContent?.includes("Sign out")) as HTMLButtonElement;
    expect(signOutBtn).toBeDefined();
    signOutBtn.click();
    await flushAsync();

    expect(root.querySelector("form")).not.toBeNull();
    expect(fetchCalls.some((c) => c.url === "/api/auth/logout")).toBe(true);
  });

  it("TestWebConversationsAndTranscriptPaginationAllRoles", async () => {
    document.body.replaceChildren();
    const root = document.createElement("div");
    document.body.append(root);

    const mockFetch = makeFetchMock([
      {
        method: "GET",
        pathPrefix: "/api/auth/me",
        handler: () => ({ status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/20/messages",
        handler: (url) => {
          if (url.includes("before_id=103")) {
            return {
              status: 200,
              body: {
                messages: [
                  {
                    id: 101,
                    role: "user",
                    kind: "synthetic_trigger",
                    content: "[Owner forwarded an email without additional commentary. Inspect the untrusted email data below.]",
                    created_at: "2026-12-08T09:00:00Z",
                  },
                  {
                    id: 102,
                    role: "tool",
                    kind: "email_data",
                    content: "Subject: Invoice\nBody:\nPlease review",
                    created_at: "2026-12-08T09:00:01Z",
                  },
                ],
                has_more: false,
                next_before_id: 0,
              },
            };
          }
          return {
            status: 200,
            body: {
              messages: [
                {
                  id: 103,
                  role: "assistant",
                  kind: "message",
                  content: "I reviewed the invoice.",
                  created_at: "2026-12-08T09:01:00Z",
                },
                {
                  id: 104,
                  role: "system",
                  kind: "approval_status",
                  content: "Pending action abc was approved and ran.",
                  created_at: "2026-12-08T09:02:00Z",
                },
              ],
              has_more: true,
              next_before_id: 103,
            },
          };
        },
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations",
        handler: (url) => {
          if (url.includes("cursor=page2cursor")) {
            return {
              status: 200,
              body: {
                conversations: [
                  {
                    id: 30,
                    channel: "telegram",
                    title: "",
                    preview: "Closed chat preview",
                    message_count: 2,
                    started_at: "2026-12-07T08:00:00Z",
                    ended_at: "2026-12-07T09:00:00Z",
                    last_message_at: "2026-12-07T09:00:00Z",
                  },
                ],
                next_cursor: "",
              },
            };
          }
          return {
            status: 200,
            body: {
              conversations: [
                {
                  id: 10,
                  channel: "telegram",
                  title: "",
                  preview: "Active telegram preview",
                  message_count: 1,
                  started_at: "2026-12-08T10:00:00Z",
                  ended_at: null,
                  last_message_at: "2026-12-08T10:00:00Z",
                },
                {
                  id: 20,
                  channel: "email",
                  title: "Tax documents",
                  preview: "Forwarding tax forms",
                  message_count: 4,
                  started_at: "2026-12-08T09:00:00Z",
                  ended_at: null,
                  last_message_at: "2026-12-08T09:02:00Z",
                },
              ],
              next_cursor: "page2cursor",
            },
          };
        },
      },
    ]);

    await mountApp(root, mockFetch);

    // Page 1 shows Telegram + Live on Telegram ONLY on open telegram (id=10), Email only on email (id=20).
    const rows = Array.from(root.querySelectorAll('[data-conversation-id]'));
    expect(rows.length).toBe(2);
    expect(rows[0]?.textContent).toContain("Telegram conversation");
    expect(rows[0]?.textContent).toContain("Telegram");
    expect(rows[0]?.textContent).toContain("Live on Telegram");
    expect(rows[1]?.textContent).toContain("Tax documents");
    expect(rows[1]?.textContent).toContain("Email");
    expect(rows[1]?.textContent).not.toContain("Live on Telegram");

    // Load older conversations appends page 2 and hides button.
    const loadOlderBtn = Array.from(root.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Load older conversations"),
    ) as HTMLButtonElement;
    expect(loadOlderBtn).toBeDefined();
    loadOlderBtn.click();
    await flushAsync();

    const rowsAfter = Array.from(root.querySelectorAll('[data-conversation-id]'));
    expect(rowsAfter.length).toBe(3);
    expect(rowsAfter[2]?.textContent).toContain("Closed chat preview");
    expect(rowsAfter[2]?.textContent).toContain("Telegram");
    expect(rowsAfter[2]?.textContent).not.toContain("Live on Telegram");
    expect(
      Array.from(root.querySelectorAll("button")).find((b) => b.textContent?.includes("Load older conversations")),
    ).toBeUndefined();

    // Open email conversation -> loads newest 2 messages + "Load earlier messages" button.
    (rowsAfter[1] as HTMLButtonElement).click();
    await flushAsync();

    expect(root.textContent).toContain("I reviewed the invoice.");
    expect(root.textContent).toContain("Pending action abc was approved and ran.");
    expect(root.textContent).toContain("Read-only view — send messages and approve actions in Telegram or email");

    // Load earlier messages prepends older 2 messages in chronological order.
    const loadEarlierBtn = Array.from(root.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("Load earlier messages"),
    ) as HTMLButtonElement;
    expect(loadEarlierBtn).toBeDefined();
    loadEarlierBtn.click();
    await flushAsync();

    const msgNodes = Array.from(root.querySelectorAll("[data-message-id]"));
    expect(msgNodes.map((n) => n.getAttribute("data-message-id"))).toEqual(["101", "102", "103", "104"]);
    expect(msgNodes[1]?.textContent).toContain("Subject: Invoice");
    expect(msgNodes[1]?.textContent).not.toContain("[data]");
  });

  it("TestWebSessionExpiry401ClearsDOM", async () => {
    document.body.replaceChildren();
    const root = document.createElement("div");
    document.body.append(root);

    let expired = false;
    const mockFetch = makeFetchMock([
      {
        method: "GET",
        pathPrefix: "/api/auth/me",
        handler: () => ({ status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/1/messages",
        handler: () => {
          if (expired) {
            return { status: 401, body: { error: { code: "unauthorized", message: "authentication required" } } };
          }
          return {
            status: 200,
            body: {
              messages: [{ id: 11, role: "assistant", kind: "message", content: "Sensitive transcript content", created_at: "2026-12-08T10:00:00Z" }],
              has_more: false,
              next_before_id: 0,
            },
          };
        },
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/2/messages",
        handler: () => ({ status: 401, body: { error: { code: "unauthorized", message: "authentication required" } } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations",
        handler: () => ({
          status: 200,
          body: {
            conversations: [
              { id: 1, channel: "telegram", title: "", preview: "First secret preview", message_count: 1, started_at: "2026-12-08T10:00:00Z", ended_at: null, last_message_at: "2026-12-08T10:00:00Z" },
              { id: 2, channel: "telegram", title: "", preview: "Second secret preview", message_count: 1, started_at: "2026-12-08T09:00:00Z", ended_at: null, last_message_at: "2026-12-08T09:00:00Z" },
            ],
            next_cursor: "",
          },
        }),
      },
    ]);

    await mountApp(root, mockFetch);
    const conv1 = root.querySelector('[data-conversation-id="1"]') as HTMLButtonElement;
    conv1.click();
    await flushAsync();
    expect(root.textContent).toContain("Sensitive transcript content");

    // Session expires -> clicking another conversation gets 401 -> immediately wipes DOM and shows login.
    expired = true;
    const conv2 = root.querySelector('[data-conversation-id="2"]') as HTMLButtonElement;
    conv2.click();
    await flushAsync();

    expect(root.textContent).not.toContain("Sensitive transcript content");
    expect(root.textContent).not.toContain("First secret preview");
    expect(root.textContent).not.toContain("Second secret preview");
    expect(root.querySelectorAll("[data-conversation-id]").length).toBe(0);
    expect(root.querySelectorAll("[data-message-id]").length).toBe(0);
    expect(root.querySelector("form")).not.toBeNull();
  });

  it("TestWebAdversarialHTMLRenderedAsPlainText", async () => {
    document.body.replaceChildren();
    const root = document.createElement("div");
    document.body.append(root);

    const payload = `<img src=x onerror=alert(1)><script>fetch('https://evil.example')</script>`;
    const mockFetch = makeFetchMock([
      {
        method: "GET",
        pathPrefix: "/api/auth/me",
        handler: () => ({ status: 200, body: { user: { id: 1, display_name: payload, login_name: "ana" } } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/5/messages",
        handler: () => ({
          status: 200,
          body: {
            messages: [
              { id: 1, role: "assistant", kind: "message", content: payload, created_at: "2026-12-08T10:00:00Z" },
              { id: 2, role: "tool", kind: "email_data", content: payload, created_at: "2026-12-08T10:00:01Z" },
            ],
            has_more: false,
            next_before_id: 0,
          },
        }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/6/messages",
        handler: () => ({
          status: 200,
          body: {
            conversation: { id: 6, channel: "app", title: payload, title_source: "manual", preview: payload, message_count: 1, started_at: "2026-12-08T10:00:00Z", ended_at: null, last_message_at: "2026-12-08T10:00:01Z", active_turn: false, last_turn_error: payload },
            messages: [
              { id: 3, role: "assistant", kind: "message", content: payload, created_at: "2026-12-08T10:00:01Z" },
            ],
            has_more: false,
            next_before_id: 0,
          },
        }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations",
        handler: () => ({
          status: 200,
          body: {
            conversations: [
              { id: 5, channel: "email", title: payload, preview: payload, message_count: 2, started_at: "2026-12-08T10:00:00Z", ended_at: null, last_message_at: "2026-12-08T10:00:01Z" },
              { id: 6, channel: "app", title: payload, title_source: "manual", preview: payload, message_count: 1, started_at: "2026-12-08T10:00:00Z", ended_at: null, last_message_at: "2026-12-08T10:00:01Z", active_turn: false, last_turn_error: payload },
            ],
            next_cursor: "",
          },
        }),
      },
    ]);

    await mountApp(root, mockFetch);
    (root.querySelector('[data-conversation-id="5"]') as HTMLButtonElement).click();
    await flushAsync();

    expect(root.querySelectorAll("script, img, iframe").length).toBe(0);
    expect(root.textContent).toContain(payload);
    const msgEl = root.querySelector('[data-message-id="1"]');
    expect(msgEl?.textContent).toContain(payload);
    expect(msgEl?.querySelectorAll("script, img").length).toBe(0);

    (root.querySelector('[data-conversation-id="6"]') as HTMLButtonElement).click();
    await flushAsync();
    expect(root.querySelectorAll("script, img, iframe").length).toBe(0);
    expect(root.querySelector("[data-turn-error]")?.textContent).toBe(payload);
    expect(root.querySelector('[data-message-id="3"]')?.textContent).toContain(payload);
  });

  it("TestWebLazyNewConversationDraftAndFirstSend", async () => {
    const root = document.createElement("div");
    document.body.append(root);

    const postCreateCalls: Array<{ message: string; client_message_id?: string }> = [];
    let convCreated = false;
    const mockFetch = makeFetchMock([
      {
        method: "GET",
        pathPrefix: "/api/auth/me",
        handler: () => ({ status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } }),
      },
      {
        method: "POST",
        pathPrefix: "/api/conversations",
        handler: (_url, init) => {
          const parsed = JSON.parse(String(init?.body ?? "{}")) as { message: string; client_message_id?: string };
          postCreateCalls.push(parsed);
          convCreated = true;
          return {
            status: 202,
            body: {
              conversation: {
                id: 501,
                channel: "app",
                title: parsed.message,
                title_source: "fallback",
                preview: parsed.message,
                message_count: 1,
                started_at: "2026-12-10T10:00:00Z",
                ended_at: null,
                last_message_at: "2026-12-10T10:00:00Z",
                active_turn: true,
                last_turn_error: "",
              },
              user_message: {
                id: 9001,
                role: "user",
                kind: "message",
                content: parsed.message,
                created_at: "2026-12-10T10:00:00Z",
              },
            },
          };
        },
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/501/messages",
        handler: () => ({
          status: 200,
          body: {
            conversation: {
              id: 501,
              channel: "app",
              title: "Summarize my open tasks",
              title_source: "fallback",
              preview: "Summarize my open tasks",
              message_count: 1,
              started_at: "2026-12-10T10:00:00Z",
              ended_at: null,
              last_message_at: "2026-12-10T10:00:00Z",
              active_turn: true,
              last_turn_error: "",
            },
            messages: [
              {
                id: 9001,
                role: "user",
                kind: "message",
                content: "Summarize my open tasks",
                created_at: "2026-12-10T10:00:00Z",
              },
            ],
            has_more: false,
            next_before_id: 0,
          },
        }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations",
        handler: () => ({
          status: 200,
          body: {
            conversations: convCreated
              ? [
                  {
                    id: 501,
                    channel: "app",
                    title: "Summarize my open tasks",
                    title_source: "fallback",
                    preview: "Summarize my open tasks",
                    message_count: 1,
                    started_at: "2026-12-10T10:00:00Z",
                    ended_at: null,
                    last_message_at: "2026-12-10T10:00:00Z",
                    active_turn: true,
                    last_turn_error: "",
                  },
                ]
              : [],
            next_cursor: "",
          },
        }),
      },
    ]);

    await mountApp(root, mockFetch);

    // Click "New conversation" -> enters lazy draft #new with ZERO POST /api/conversations calls.
    const newBtn = Array.from(root.querySelectorAll("button")).find((b) =>
      b.textContent?.includes("New conversation"),
    ) as HTMLButtonElement;
    expect(newBtn).toBeDefined();
    newBtn.click();
    expect(window.location.hash).toBe("#new");
    expect(postCreateCalls.length).toBe(0);

    const textarea = root.querySelector("textarea.composer-input") as HTMLTextAreaElement;
    const sendBtn = root.querySelector("button.composer-send") as HTMLButtonElement;
    expect(textarea).not.toBeNull();
    expect(sendBtn).not.toBeNull();
    expect(sendBtn.disabled).toBe(true);

    // Whitespace-only input keeps Send disabled.
    textarea.value = "   \n  ";
    textarea.dispatchEvent(new Event("input", { bubbles: true }));
    expect(sendBtn.disabled).toBe(true);

    // Real first send creates 'app' conversation, sets #c/501, hides channel badge, shows processing indicator & disables Send.
    textarea.value = "Summarize my open tasks";
    textarea.dispatchEvent(new Event("input", { bubbles: true }));
    expect(sendBtn.disabled).toBe(false);
    sendBtn.click();
    await flushAsync();

    expect(postCreateCalls.length).toBe(1);
    expect(postCreateCalls[0]?.message).toBe("Summarize my open tasks");
    expect((postCreateCalls[0]?.client_message_id ?? "").length).toBeGreaterThan(4);
    expect(window.location.hash).toBe("#c/501");

    const convRow = root.querySelector('[data-conversation-id="501"]') as HTMLElement;
    expect(convRow).not.toBeNull();
    expect(convRow.textContent).toContain("Summarize my open tasks");
    expect(convRow.textContent).not.toContain("Telegram");
    expect(convRow.textContent).not.toContain("Email");
    expect(convRow.textContent).not.toContain("Live on Telegram");

    expect(root.querySelector('[data-message-id="9001"]')?.textContent).toContain("Summarize my open tasks");
    expect(root.querySelector("[data-processing-indicator]")).not.toBeNull();
    expect((root.querySelector("button.composer-send") as HTMLButtonElement).disabled).toBe(true);
    expect(root.querySelector(".readonly-banner")).toBeNull();
  });

  it("TestWebIncrementalAfterIdPollingPreservesFocusAndTurnError", async () => {
    vi.useFakeTimers();
    try {
      const root = document.createElement("div");
      document.body.append(root);

      let turnState: "turn1_active" | "turn1_done" | "turn2_active" | "turn2_err" = "turn1_active";
      const afterIds: string[] = [];

      const mockFetch = makeFetchMock([
        {
          method: "GET",
          pathPrefix: "/api/auth/me",
          handler: () => ({ status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } }),
        },
        {
          method: "POST",
          pathPrefix: "/api/conversations/501/messages",
          handler: (_url, init) => {
            const body = JSON.parse(String(init?.body ?? "{}")) as { message: string };
            turnState = "turn2_active";
            return {
              status: 202,
              body: {
                conversation: {
                  id: 501,
                  channel: "app",
                  title: "Open task summary",
                  title_source: "auto",
                  preview: body.message,
                  message_count: 3,
                  started_at: "2026-12-10T10:00:00Z",
                  ended_at: null,
                  last_message_at: "2026-12-10T10:02:00Z",
                  active_turn: true,
                  last_turn_error: "",
                },
                user_message: {
                  id: 9003,
                  role: "user",
                  kind: "message",
                  content: body.message,
                  created_at: "2026-12-10T10:02:00Z",
                },
              },
            };
          },
        },
        {
          method: "GET",
          pathPrefix: "/api/conversations/501/messages",
          handler: (url) => {
            const u = new URL(url, "http://localhost");
            const after = u.searchParams.get("after_id");
            if (after) {
              afterIds.push(after);
              if (turnState === "turn1_active") {
                turnState = "turn1_done";
                return {
                  status: 200,
                  body: {
                    conversation: {
                      id: 501,
                      channel: "app",
                      title: "Open task summary",
                      title_source: "auto",
                      preview: "Here is your task summary.",
                      message_count: 2,
                      started_at: "2026-12-10T10:00:00Z",
                      ended_at: null,
                      last_message_at: "2026-12-10T10:01:00Z",
                      active_turn: false,
                      last_turn_error: "",
                    },
                    messages: [
                      {
                        id: 9002,
                        role: "assistant",
                        kind: "message",
                        content: "Here is your task summary.",
                        created_at: "2026-12-10T10:01:00Z",
                      },
                    ],
                    has_more: false,
                    next_before_id: 0,
                  },
                };
              }
              turnState = "turn2_err";
              return {
                status: 200,
                body: {
                  conversation: {
                    id: 501,
                    channel: "app",
                    title: "Open task summary",
                    title_source: "auto",
                    preview: "Trigger error",
                    message_count: 3,
                    started_at: "2026-12-10T10:00:00Z",
                    ended_at: null,
                    last_message_at: "2026-12-10T10:02:00Z",
                    active_turn: false,
                    last_turn_error: "All configured AI models failed to respond.",
                  },
                  messages: [],
                  has_more: false,
                  next_before_id: 0,
                },
              };
            }
            return {
              status: 200,
              body: {
                conversation: {
                  id: 501,
                  channel: "app",
                  title: "Summarize my open tasks",
                  title_source: "fallback",
                  preview: "Summarize my open tasks",
                  message_count: 1,
                  started_at: "2026-12-10T10:00:00Z",
                  ended_at: null,
                  last_message_at: "2026-12-10T10:00:00Z",
                  active_turn: true,
                  last_turn_error: "",
                },
                messages: [
                  {
                    id: 9001,
                    role: "user",
                    kind: "message",
                    content: "Summarize my open tasks",
                    created_at: "2026-12-10T10:00:00Z",
                  },
                ],
                has_more: false,
                next_before_id: 0,
              },
            };
          },
        },
        {
          method: "GET",
          pathPrefix: "/api/conversations",
          handler: () => ({
            status: 200,
            body: {
              conversations: [
                {
                  id: 501,
                  channel: "app",
                  title: "Summarize my open tasks",
                  title_source: "fallback",
                  preview: "Summarize my open tasks",
                  message_count: 1,
                  started_at: "2026-12-10T10:00:00Z",
                  ended_at: null,
                  last_message_at: "2026-12-10T10:00:00Z",
                  active_turn: true,
                  last_turn_error: "",
                },
              ],
              next_cursor: "",
            },
          }),
        },
      ]);

      window.location.hash = "#c/501";
      await mountApp(root, mockFetch);

      // Focus composer textarea and type draft while turn 1 is running.
      const textarea = root.querySelector("textarea.composer-input") as HTMLTextAreaElement;
      textarea.focus();
      textarea.value = "Draft typed mid-turn";
      textarea.dispatchEvent(new Event("input", { bubbles: true }));
      expect(document.activeElement).toBe(textarea);

      // Advance fake clock to trigger incremental after_id=9001 poll.
      await vi.advanceTimersByTimeAsync(1100);

      expect(afterIds).toEqual(["9001"]);
      expect(root.querySelector("textarea.composer-input")).toBe(textarea);
      expect(textarea.value).toBe("Draft typed mid-turn");
      expect(document.activeElement).toBe(textarea);
      expect(root.querySelector('[data-message-id="9002"]')?.textContent).toContain("Here is your task summary.");
      expect(root.querySelector(".transcript-title")?.textContent).toBe("Open task summary");
      expect(root.querySelector('[data-conversation-id="501"]')?.textContent).toContain("Open task summary");
      expect(root.querySelector("[data-processing-indicator]")).toBeNull();

      // Send follow-up triggering last_turn_error out-of-band.
      textarea.value = "Trigger error";
      textarea.dispatchEvent(new Event("input", { bubbles: true }));
      const sendBtn = root.querySelector("button.composer-send") as HTMLButtonElement;
      sendBtn.click();
      await Promise.resolve();
      await Promise.resolve();

      await vi.advanceTimersByTimeAsync(1100);
      expect(afterIds).toEqual(["9001", "9003"]);
      const errBanner = root.querySelector("[data-turn-error]") as HTMLElement;
      expect(errBanner).not.toBeNull();
      expect(errBanner.textContent).toContain("All configured AI models failed to respond.");
      expect(root.querySelectorAll(".msg-assistant").length).toBe(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("TestWebHashRoutingReloadAndInlineRenameAcrossChannels", async () => {
    const root = document.createElement("div");
    document.body.append(root);

    const renameCalls: Array<{ id: number; title: string }> = [];
    const convs: Record<number, { id: number; channel: "app" | "telegram" | "email"; title: string; title_source: string; preview: string; message_count: number; started_at: string; ended_at: string | null; last_message_at: string; active_turn: boolean; last_turn_error: string }> = {
      77: {
        id: 77,
        channel: "app",
        title: "Deep link chat",
        title_source: "auto",
        preview: "Saved reply",
        message_count: 1,
        started_at: "2026-12-08T10:00:00Z",
        ended_at: null,
        last_message_at: "2026-12-08T10:00:00Z",
        active_turn: false,
        last_turn_error: "",
      },
      10: {
        id: 10,
        channel: "telegram",
        title: "",
        title_source: "none",
        preview: "Telegram thread",
        message_count: 1,
        started_at: "2026-12-09T10:00:00Z",
        ended_at: null,
        last_message_at: "2026-12-09T10:00:00Z",
        active_turn: false,
        last_turn_error: "",
      },
      20: {
        id: 20,
        channel: "email",
        title: "Tax documents",
        title_source: "none",
        preview: "Email thread",
        message_count: 1,
        started_at: "2026-12-09T09:00:00Z",
        ended_at: null,
        last_message_at: "2026-12-09T09:00:00Z",
        active_turn: false,
        last_turn_error: "",
      },
    };

    const mockFetch = makeFetchMock([
      {
        method: "GET",
        pathPrefix: "/api/auth/me",
        handler: () => ({ status: 200, body: { user: { id: 1, display_name: "Ana", login_name: "ana" } } }),
      },
      {
        method: "PATCH",
        pathPrefix: "/api/conversations/",
        handler: (url, init) => {
          const id = Number(url.split("/").pop());
          const body = JSON.parse(String(init?.body ?? "{}")) as { title: string };
          renameCalls.push({ id, title: body.title });
          convs[id] = { ...convs[id]!, title: body.title, title_source: "manual" };
          return { status: 200, body: { conversation: convs[id] } };
        },
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/77/messages",
        handler: () => ({
          status: 200,
          body: {
            conversation: convs[77],
            messages: [{ id: 1, role: "assistant", kind: "message", content: "Restored on hash reload", created_at: "2026-12-08T10:00:00Z" }],
            has_more: false,
            next_before_id: 0,
          },
        }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/10/messages",
        handler: () => ({ status: 200, body: { conversation: convs[10], messages: [], has_more: false, next_before_id: 0 } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/20/messages",
        handler: () => ({ status: 200, body: { conversation: convs[20], messages: [], has_more: false, next_before_id: 0 } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations/77",
        handler: () => ({ status: 200, body: { conversation: convs[77] } }),
      },
      {
        method: "GET",
        pathPrefix: "/api/conversations",
        handler: () => ({
          status: 200,
          body: {
            conversations: [convs[10], convs[20]],
            next_cursor: "",
          },
        }),
      },
    ]);

    window.location.hash = "#c/77";
    await mountApp(root, mockFetch);

    // Reloaded directly to #c/77 even though it wasn't on page 1.
    expect(root.textContent).toContain("Deep link chat");
    expect(root.textContent).toContain("Restored on hash reload");

    // Rename across app (77), telegram (10), and email (20); reject blank titles client-side.
    for (const tc of [
      { id: 77, next: "App Renamed" },
      { id: 10, next: "Telegram Renamed" },
      { id: 20, next: "Email Renamed" },
    ]) {
      if (tc.id !== 77) {
        (root.querySelector(`[data-conversation-id="${tc.id}"]`) as HTMLButtonElement).click();
        await flushAsync();
      }
      const renameBtn = Array.from(root.querySelectorAll("button")).find((b) =>
        b.textContent?.trim() === "Rename",
      ) as HTMLButtonElement;
      expect(renameBtn).toBeDefined();
      renameBtn.click();

      const renameInput = root.querySelector("input.rename-input") as HTMLInputElement;
      const saveBtn = root.querySelector("button.rename-save") as HTMLButtonElement;
      expect(renameInput).not.toBeNull();

      renameInput.value = "   ";
      saveBtn.click();
      expect(renameCalls.some((c) => c.title.trim() === "")).toBe(false);
      expect(root.textContent).toContain("Title cannot be empty");

      renameInput.value = tc.next;
      saveBtn.click();
      await flushAsync();
      expect(root.querySelector(".transcript-title")?.textContent).toBe(tc.next);
    }

    expect(renameCalls).toEqual([
      { id: 77, title: "App Renamed" },
      { id: 10, title: "Telegram Renamed" },
      { id: 20, title: "Email Renamed" },
    ]);
  });

  it("TestWebSourceForbidsInnerHTML", () => {
    const srcDir = path.resolve(process.cwd(), "src");
    const forbidden = /\b(innerHTML|outerHTML|insertAdjacentHTML|document\.write)\b/;
    for (const entry of fs.readdirSync(srcDir)) {
      if (!entry.endsWith(".ts") || entry.endsWith(".test.ts")) {
        continue;
      }
      const content = fs.readFileSync(path.join(srcDir, entry), "utf8");
      expect(content, `forbidden HTML sink found in ${entry}`).not.toMatch(forbidden);
    }
  });
});
