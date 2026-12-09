import type { AuthUser, ConversationMessage, ConversationSummary } from "./api";

export interface AppState {
  phase: "loading" | "startup_error" | "login" | "signed_in";
  startupError: string;
  loginError: string;
  loginNotice: string;
  loginPending: boolean;
  user: AuthUser | null;
  conversations: ConversationSummary[];
  nextCursor: string;
  loadingMoreConversations: boolean;
  listError: string;
  selectedId: number | null;
  messages: ConversationMessage[];
  hasMoreMessages: boolean;
  nextBeforeId: number;
  loadingMessages: boolean;
  loadingEarlierMessages: boolean;
  messagesError: string;
  mobileReading: boolean;
}

export interface ViewHandlers {
  onRetryStartup(): void;
  onLogin(loginName: string, password: string): void;
  onLogout(): void;
  onSelectConversation(id: number): void;
  onLoadOlderConversations(): void;
  onLoadEarlierMessages(): void;
  onBackToList(): void;
}

function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  className?: string,
  text?: string,
): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (className) {
    node.className = className;
  }
  if (text !== undefined) {
    node.textContent = text;
  }
  return node;
}

function formatTimestamp(iso: string | null): string {
  if (!iso) {
    return "";
  }
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) {
    return iso;
  }
  try {
    return new Intl.DateTimeFormat(undefined, {
      dateStyle: "medium",
      timeStyle: "short",
    }).format(new Date(ms));
  } catch {
    return new Date(ms).toISOString();
  }
}

export function conversationTitle(c: ConversationSummary): string {
  if (c.title.trim() !== "") {
    return c.title;
  }
  return c.channel === "email" ? "Email conversation" : "Telegram conversation";
}

function channelLabel(channel: ConversationSummary["channel"]): string {
  return channel === "email" ? "Email" : "Telegram";
}

export function renderApp(root: HTMLElement, state: AppState, handlers: ViewHandlers): void {
  if (state.phase === "loading") {
    const shell = el("div", "auth-shell");
    const card = el("div", "auth-card");
    card.append(el("h1", "auth-title", "Nestor"), el("p", "auth-subtitle", "Checking session..."));
    shell.append(card);
    root.replaceChildren(shell);
    return;
  }

  if (state.phase === "startup_error") {
    const shell = el("div", "auth-shell");
    const card = el("div", "auth-card");
    card.append(
      el("h1", "auth-title", "Nestor"),
      el("div", "banner banner-error", state.startupError || "Unable to reach Nestor."),
    );
    const retryBtn = el("button", "btn btn-primary", "Retry");
    retryBtn.type = "button";
    retryBtn.addEventListener("click", handlers.onRetryStartup);
    card.append(retryBtn);
    shell.append(card);
    root.replaceChildren(shell);
    return;
  }

  if (state.phase === "login" || !state.user) {
    root.replaceChildren(renderLoginView(state, handlers));
    return;
  }

  root.replaceChildren(renderWorkspaceView(state, state.user, handlers));
}

function renderLoginView(state: AppState, handlers: ViewHandlers): HTMLElement {
  const shell = el("div", "auth-shell");
  const card = el("main", "auth-card");

  card.append(
    el("h1", "auth-title", "Sign in to Nestor"),
    el("p", "auth-subtitle", "Read-only archive of your Telegram and email conversations."),
  );

  if (state.loginNotice) {
    const notice = el("div", "banner banner-info", state.loginNotice);
    notice.setAttribute("role", "status");
    card.append(notice);
  }
  if (state.loginError) {
    const errBox = el("div", "banner banner-error", state.loginError);
    errBox.setAttribute("role", "alert");
    card.append(errBox);
  }

  const form = el("form", "auth-form");
  const userField = el("div", "field");
  const userLabel = el("label", undefined, "Login name");
  userLabel.htmlFor = "login_name";
  const userInput = el("input");
  userInput.id = "login_name";
  userInput.name = "login_name";
  userInput.type = "text";
  userInput.autocomplete = "username";
  userInput.required = true;
  userField.append(userLabel, userInput);

  const passField = el("div", "field");
  const passLabel = el("label", undefined, "Password");
  passLabel.htmlFor = "password";
  const passInput = el("input");
  passInput.id = "password";
  passInput.name = "password";
  passInput.type = "password";
  passInput.autocomplete = "current-password";
  passInput.required = true;
  passField.append(passLabel, passInput);

  const submitBtn = el("button", "btn btn-primary", state.loginPending ? "Signing in..." : "Sign in");
  submitBtn.type = "submit";
  submitBtn.disabled = state.loginPending;

  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    handlers.onLogin(userInput.value, passInput.value);
  });

  form.append(userField, passField, submitBtn);
  card.append(form);
  shell.append(card);
  return shell;
}

function renderWorkspaceView(state: AppState, user: AuthUser, handlers: ViewHandlers): HTMLElement {
  const workspace = el("div", "workspace");

  const header = el("header", "topbar");
  const brand = el("div", "brand", "Nestor");
  const controls = el("div", "user-controls");
  const nameEl = el("span", "user-name", user.display_name || user.login_name);
  const logoutBtn = el("button", "btn", "Sign out");
  logoutBtn.type = "button";
  logoutBtn.addEventListener("click", handlers.onLogout);
  controls.append(nameEl, logoutBtn);
  header.append(brand, controls);

  const split = el("div", state.mobileReading ? "split-pane is-reading" : "split-pane");
  split.append(renderSidebar(state, handlers), renderTranscriptPane(state, handlers));

  const footer = el(
    "footer",
    "readonly-footer",
    "Read-only view — send messages and approve actions in Telegram or email",
  );

  workspace.append(header, split, footer);
  return workspace;
}

function renderSidebar(state: AppState, handlers: ViewHandlers): HTMLElement {
  const aside = el("aside", "sidebar");
  aside.setAttribute("aria-label", "Conversations");
  aside.append(el("div", "sidebar-header", "Conversations"));

  const list = el("div", "conv-list");

  if (state.listError) {
    const err = el("div", "banner banner-error", state.listError);
    err.setAttribute("role", "alert");
    list.append(err);
  }

  if (state.conversations.length === 0 && !state.listError) {
    list.append(el("div", "empty-state", "No conversations yet."));
  } else {
    for (const conv of state.conversations) {
      const btn = el(
        "button",
        conv.id === state.selectedId ? "conv-item is-selected" : "conv-item",
      );
      btn.type = "button";
      btn.setAttribute("data-conversation-id", String(conv.id));
      btn.addEventListener("click", () => handlers.onSelectConversation(conv.id));

      const top = el("div", "conv-row-top");
      top.append(
        el("span", "conv-title", conversationTitle(conv)),
        el("span", "conv-time", formatTimestamp(conv.last_message_at ?? conv.started_at)),
      );

      const meta = el("div", "conv-meta");
      meta.append(el("span", "badge", channelLabel(conv.channel)));
      if (conv.channel === "telegram" && conv.ended_at === null) {
        meta.append(el("span", "badge badge-active", "Active"));
      }
      meta.append(
        el("span", undefined, `${conv.message_count} ${conv.message_count === 1 ? "message" : "messages"}`),
      );

      btn.append(top, meta);
      if (conv.preview) {
        btn.append(el("div", "conv-preview", conv.preview));
      }
      list.append(btn);
    }
  }

  if (state.nextCursor) {
    const wrap = el("div", "list-footer");
    const olderBtn = el(
      "button",
      "btn",
      state.loadingMoreConversations ? "Loading..." : "Load older conversations",
    );
    olderBtn.type = "button";
    olderBtn.disabled = state.loadingMoreConversations;
    olderBtn.addEventListener("click", handlers.onLoadOlderConversations);
    wrap.append(olderBtn);
    list.append(wrap);
  }

  aside.append(list);
  return aside;
}

function renderTranscriptPane(state: AppState, handlers: ViewHandlers): HTMLElement {
  const main = el("main", "transcript-pane");
  const selected = state.conversations.find((c) => c.id === state.selectedId) ?? null;

  if (!selected) {
    main.append(el("div", "empty-state", "Select a conversation to read its transcript."));
    return main;
  }

  const header = el("div", "transcript-header");
  const headingWrap = el("div", "transcript-heading-wrap");

  const backBtn = el("button", "btn back-btn", "Back to conversations");
  backBtn.type = "button";
  backBtn.addEventListener("click", handlers.onBackToList);

  const titleEl = el("h2", "transcript-title", conversationTitle(selected));
  const channelBadge = el("span", "badge", channelLabel(selected.channel));
  headingWrap.append(backBtn, titleEl, channelBadge);

  if (selected.channel === "telegram" && selected.ended_at === null) {
    headingWrap.append(el("span", "badge badge-active", "Active"));
  }

  const countEl = el(
    "span",
    "transcript-count",
    `${selected.message_count} ${selected.message_count === 1 ? "message" : "messages"}`,
  );
  header.append(headingWrap, countEl);
  main.append(header);

  const scroll = el("div", "transcript-scroll");
  const col = el("div", "transcript-column");

  if (state.messagesError) {
    const err = el("div", "banner banner-error", state.messagesError);
    err.setAttribute("role", "alert");
    col.append(err);
  }

  if (state.loadingMessages) {
    col.append(el("div", "empty-state", "Loading transcript..."));
  } else {
    if (state.hasMoreMessages) {
      const topPager = el("div", "pagination-top");
      const earlierBtn = el(
        "button",
        "btn",
        state.loadingEarlierMessages ? "Loading..." : "Load earlier messages",
      );
      earlierBtn.type = "button";
      earlierBtn.disabled = state.loadingEarlierMessages;
      earlierBtn.addEventListener("click", handlers.onLoadEarlierMessages);
      topPager.append(earlierBtn);
      col.append(topPager);
    }

    if (state.messages.length === 0 && !state.messagesError) {
      col.append(el("div", "empty-state", "No messages in this conversation."));
    } else {
      for (const msg of state.messages) {
        col.append(renderMessageRow(msg));
      }
    }
  }

  scroll.append(col);
  main.append(scroll);
  return main;
}

function renderMessageRow(msg: ConversationMessage): HTMLElement {
  if (msg.role === "user" && msg.kind === "synthetic_trigger") {
    const row = el("div", "msg-row msg-trigger");
    row.setAttribute("data-message-id", String(msg.id));
    row.append(
      el("div", "trigger-pill", msg.content),
      el("div", "msg-meta", formatTimestamp(msg.created_at)),
    );
    return row;
  }

  if (msg.role === "tool" || msg.kind === "email_data") {
    const row = el("div", "msg-row msg-email-data");
    row.setAttribute("data-message-id", String(msg.id));
    const details = el("details", "email-data-block");
    details.open = true;
    const summary = el("summary", undefined, "Email & attachment data (untrusted)");
    const pre = el("pre", "email-data-pre", msg.content);
    details.append(summary, pre);
    row.append(details, el("div", "msg-meta", formatTimestamp(msg.created_at)));
    return row;
  }

  if (msg.role === "system" || msg.kind === "approval_status") {
    const row = el("div", "msg-row msg-system");
    row.setAttribute("data-message-id", String(msg.id));
    row.append(
      el("div", "system-status", msg.content),
      el("div", "msg-meta", formatTimestamp(msg.created_at)),
    );
    return row;
  }

  const isUser = msg.role === "user";
  const row = el("div", isUser ? "msg-row msg-user" : "msg-row msg-assistant");
  row.setAttribute("data-message-id", String(msg.id));
  row.append(
    el("div", "bubble", msg.content),
    el("div", "msg-meta", `${isUser ? "You" : "Nestor"} · ${formatTimestamp(msg.created_at)}`),
  );
  return row;
}
