import type { AuthUser, ConversationMessage, ConversationSummary } from "./api";

export type WorkspaceViewMode = "none" | "draft" | "conversation";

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
  viewMode: WorkspaceViewMode;
  selectedId: number | null;
  selectedFallback: ConversationSummary | null;
  messages: ConversationMessage[];
  hasMoreMessages: boolean;
  nextBeforeId: number;
  loadingMessages: boolean;
  loadingEarlierMessages: boolean;
  messagesError: string;
  composerText: string;
  sendingMessage: boolean;
  sendError: string;
  renaming: boolean;
  renameDraft: string;
  renamePending: boolean;
  renameError: string;
  mobileReading: boolean;
}

export interface ViewHandlers {
  onRetryStartup(): void;
  onLogin(loginName: string, password: string): void;
  onLogout(): void;
  onStartNewConversation(): void;
  onSelectConversation(id: number): void;
  onLoadOlderConversations(): void;
  onLoadEarlierMessages(): void;
  onComposerInput(value: string): void;
  onSendMessage(value?: string): void;
  onStartRename(): void;
  onRenameInput(value: string): void;
  onSubmitRename(value?: string): void;
  onCancelRename(): void;
  onBackToList(): void;
}

interface WorkspaceRefs {
  handlersRef: { current: ViewHandlers };
  workspace: HTMLElement;
  userNameEl: HTMLElement;
  split: HTMLElement;
  newConvBtn: HTMLButtonElement;
  listErrorEl: HTMLElement;
  convItemsWrap: HTMLElement;
  convRows: Map<number, HTMLButtonElement>;
  listEmptyEl: HTMLElement;
  listFooterEl: HTMLElement;
  loadOlderBtn: HTMLButtonElement;
  transcriptPane: HTMLElement;
  header: HTMLElement;
  titleEl: HTMLElement;
  badgesEl: HTMLElement;
  renameTriggerBtn: HTMLButtonElement;
  countEl: HTMLElement;
  renameBar: HTMLElement;
  renameInput: HTMLInputElement;
  renameSaveBtn: HTMLButtonElement;
  renameCancelBtn: HTMLButtonElement;
  renameErrorEl: HTMLElement;
  scrollEl: HTMLElement;
  colEl: HTMLElement;
  messagesErrorEl: HTMLElement;
  earlierWrapEl: HTMLElement;
  earlierBtn: HTMLButtonElement;
  msgListEl: HTMLElement;
  msgNodes: Map<number, HTMLElement>;
  msgEmptyEl: HTMLElement;
  processingEl: HTMLElement;
  turnErrorEl: HTMLElement;
  readonlyBannerEl: HTMLElement;
  composerWrap: HTMLElement;
  sendErrorEl: HTMLElement;
  composerInput: HTMLTextAreaElement;
  composerSendBtn: HTMLButtonElement;
  renderedConvKey: string;
}

const workspaceRegistry = new WeakMap<HTMLElement, WorkspaceRefs>();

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
  if (c.channel === "app") {
    return "New conversation";
  }
  return c.channel === "email" ? "Email conversation" : "Telegram conversation";
}

function resolveSelectedConversation(state: AppState): ConversationSummary | null {
  if (state.viewMode !== "conversation" || state.selectedId === null) {
    return null;
  }
  return state.conversations.find((c) => c.id === state.selectedId) ?? state.selectedFallback;
}

function renderExternalBadges(target: HTMLElement, conv: ConversationSummary): void {
  target.replaceChildren();
  if (conv.channel === "telegram") {
    target.append(el("span", "badge", "Telegram"));
    if (conv.ended_at === null) {
      target.append(el("span", "badge badge-active", "Live on Telegram"));
    }
  } else if (conv.channel === "email") {
    target.append(el("span", "badge", "Email"));
  }
}

export function renderApp(root: HTMLElement, state: AppState, handlers: ViewHandlers): void {
  if (state.phase === "loading") {
    workspaceRegistry.delete(root);
    const shell = el("div", "auth-shell");
    const card = el("div", "auth-card");
    card.append(el("h1", "auth-title", "Nestor"), el("p", "auth-subtitle", "Checking session..."));
    shell.append(card);
    root.replaceChildren(shell);
    return;
  }

  if (state.phase === "startup_error") {
    workspaceRegistry.delete(root);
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
    workspaceRegistry.delete(root);
    root.replaceChildren(renderLoginView(state, handlers));
    return;
  }

  let refs = workspaceRegistry.get(root);
  if (!refs) {
    refs = createWorkspaceRefs(handlers);
    workspaceRegistry.set(root, refs);
    root.replaceChildren(refs.workspace);
  } else {
    refs.handlersRef.current = handlers;
  }
  patchWorkspaceView(refs, state, state.user);
}

function renderLoginView(state: AppState, handlers: ViewHandlers): HTMLElement {
  const shell = el("div", "auth-shell");
  const card = el("main", "auth-card");

  card.append(
    el("h1", "auth-title", "Sign in to Nestor"),
    el("p", "auth-subtitle", "Chat with Nestor and review your Telegram and email conversations."),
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

function createWorkspaceRefs(initialHandlers: ViewHandlers): WorkspaceRefs {
  const handlersRef = { current: initialHandlers };

  const workspace = el("div", "workspace");
  const topbar = el("header", "topbar");
  const brand = el("div", "brand", "Nestor");
  const controls = el("div", "user-controls");
  const userNameEl = el("span", "user-name");
  const logoutBtn = el("button", "btn", "Sign out");
  logoutBtn.type = "button";
  logoutBtn.addEventListener("click", () => handlersRef.current.onLogout());
  controls.append(userNameEl, logoutBtn);
  topbar.append(brand, controls);

  const split = el("div", "split-pane");

  const aside = el("aside", "sidebar");
  aside.setAttribute("aria-label", "Conversations");
  const sidebarHeader = el("div", "sidebar-header");
  const sidebarTitle = el("span", undefined, "Conversations");
  const newConvBtn = el("button", "btn btn-primary new-conv-btn", "New conversation");
  newConvBtn.type = "button";
  newConvBtn.addEventListener("click", () => handlersRef.current.onStartNewConversation());
  sidebarHeader.append(sidebarTitle, newConvBtn);

  const listWrap = el("div", "conv-list");
  const listErrorEl = el("div", "banner banner-error");
  listErrorEl.setAttribute("role", "alert");
  const convItemsWrap = el("div", "conv-items");
  const listEmptyEl = el("div", "empty-state", "No conversations yet.");
  const listFooterEl = el("div", "list-footer");
  const loadOlderBtn = el("button", "btn", "Load older conversations");
  loadOlderBtn.type = "button";
  loadOlderBtn.addEventListener("click", () => handlersRef.current.onLoadOlderConversations());
  listFooterEl.append(loadOlderBtn);
  listWrap.append(convItemsWrap);
  aside.append(sidebarHeader, listWrap);

  const transcriptPane = el("main", "transcript-pane");
  const header = el("div", "transcript-header");
  const headingWrap = el("div", "transcript-heading-wrap");
  const backBtn = el("button", "btn back-btn", "Back to conversations");
  backBtn.type = "button";
  backBtn.addEventListener("click", () => handlersRef.current.onBackToList());
  const titleEl = el("h2", "transcript-title");
  const badgesEl = el("span", "header-badges");
  const renameTriggerBtn = el("button", "btn btn-ghost rename-trigger", "Rename");
  renameTriggerBtn.type = "button";
  renameTriggerBtn.addEventListener("click", () => handlersRef.current.onStartRename());
  headingWrap.append(backBtn, titleEl, badgesEl, renameTriggerBtn);
  const countEl = el("span", "transcript-count");
  header.append(headingWrap, countEl);

  const renameBar = el("div", "rename-bar");
  const renameControls = el("div", "rename-controls");
  const renameInput = el("input", "rename-input");
  renameInput.type = "text";
  renameInput.setAttribute("aria-label", "Conversation title");
  renameInput.maxLength = 120;
  renameInput.addEventListener("input", () => {
    handlersRef.current.onRenameInput(renameInput.value);
  });
  renameInput.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      handlersRef.current.onSubmitRename(renameInput.value);
    } else if (ev.key === "Escape") {
      ev.preventDefault();
      handlersRef.current.onCancelRename();
    }
  });
  const renameSaveBtn = el("button", "btn btn-primary rename-save", "Save");
  renameSaveBtn.type = "button";
  renameSaveBtn.addEventListener("click", () => handlersRef.current.onSubmitRename(renameInput.value));
  const renameCancelBtn = el("button", "btn rename-cancel", "Cancel");
  renameCancelBtn.type = "button";
  renameCancelBtn.addEventListener("click", () => handlersRef.current.onCancelRename());
  renameControls.append(renameInput, renameSaveBtn, renameCancelBtn);
  const renameErrorEl = el("div", "banner banner-error");
  renameErrorEl.setAttribute("role", "alert");
  renameBar.append(renameControls);

  const scrollEl = el("div", "transcript-scroll");
  const colEl = el("div", "transcript-column");
  const messagesErrorEl = el("div", "banner banner-error");
  messagesErrorEl.setAttribute("role", "alert");
  const earlierWrapEl = el("div", "pagination-top");
  const earlierBtn = el("button", "btn", "Load earlier messages");
  earlierBtn.type = "button";
  earlierBtn.addEventListener("click", () => handlersRef.current.onLoadEarlierMessages());
  earlierWrapEl.append(earlierBtn);
  const msgListEl = el("div", "msg-list");
  const msgEmptyEl = el("div", "empty-state");
  const processingEl = el("div", "processing-indicator");
  processingEl.setAttribute("data-processing-indicator", "true");
  processingEl.setAttribute("role", "status");
  processingEl.append(el("span", "processing-dot"), el("span", undefined, "Nestor is thinking..."));
  const turnErrorEl = el("div", "banner banner-error turn-error-banner");
  turnErrorEl.setAttribute("data-turn-error", "true");
  turnErrorEl.setAttribute("role", "alert");
  colEl.append(msgListEl);
  scrollEl.append(colEl);

  const readonlyBannerEl = el(
    "div",
    "readonly-banner",
    "Read-only view — send messages and approve actions in Telegram or email.",
  );

  const composerWrap = el("div", "composer");
  const sendErrorEl = el("div", "banner banner-error send-error-banner");
  sendErrorEl.setAttribute("role", "alert");
  const composerRow = el("div", "composer-row");
  const composerInput = el("textarea", "composer-input");
  composerInput.rows = 2;
  composerInput.placeholder = "Message Nestor...";
  composerInput.setAttribute("aria-label", "Message Nestor");
  composerInput.addEventListener("input", () => {
    handlersRef.current.onComposerInput(composerInput.value);
  });
  composerInput.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter" && !ev.shiftKey) {
      ev.preventDefault();
      handlersRef.current.onSendMessage(composerInput.value);
    }
  });
  const composerSendBtn = el("button", "btn btn-primary composer-send", "Send");
  composerSendBtn.type = "button";
  composerSendBtn.addEventListener("click", () => handlersRef.current.onSendMessage(composerInput.value));
  composerRow.append(composerInput, composerSendBtn);
  composerWrap.append(composerRow);

  split.append(aside, transcriptPane);
  workspace.append(topbar, split);

  return {
    handlersRef,
    workspace,
    userNameEl,
    split,
    newConvBtn,
    listErrorEl,
    convItemsWrap,
    convRows: new Map<number, HTMLButtonElement>(),
    listEmptyEl,
    listFooterEl,
    loadOlderBtn,
    transcriptPane,
    header,
    titleEl,
    badgesEl,
    renameTriggerBtn,
    countEl,
    renameBar,
    renameInput,
    renameSaveBtn,
    renameCancelBtn,
    renameErrorEl,
    scrollEl,
    colEl,
    messagesErrorEl,
    earlierWrapEl,
    earlierBtn,
    msgListEl,
    msgNodes: new Map<number, HTMLElement>(),
    msgEmptyEl,
    processingEl,
    turnErrorEl,
    readonlyBannerEl,
    composerWrap,
    sendErrorEl,
    composerInput,
    composerSendBtn,
    renderedConvKey: "",
  };
}

function patchSidebar(refs: WorkspaceRefs, state: AppState): void {
  refs.newConvBtn.className =
    state.viewMode === "draft" ? "btn btn-primary new-conv-btn is-active" : "btn btn-primary new-conv-btn";

  const listWrap = refs.convItemsWrap.parentElement!;
  if (state.listError) {
    refs.listErrorEl.textContent = state.listError;
    if (refs.listErrorEl.parentElement !== listWrap) {
      listWrap.insertBefore(refs.listErrorEl, refs.convItemsWrap);
    }
  } else {
    refs.listErrorEl.remove();
  }

  if (state.conversations.length === 0 && !state.listError) {
    refs.convRows.clear();
    refs.convItemsWrap.replaceChildren(refs.listEmptyEl);
  } else {
    refs.listEmptyEl.remove();
    const activeIds = new Set(state.conversations.map((c) => c.id));
    for (const [id, row] of refs.convRows.entries()) {
      if (!activeIds.has(id)) {
        row.remove();
        refs.convRows.delete(id);
      }
    }

    for (let i = 0; i < state.conversations.length; i++) {
      const conv = state.conversations[i]!;
      let row = refs.convRows.get(conv.id);
      if (!row) {
        row = createConversationRow(refs, conv.id);
        refs.convRows.set(conv.id, row);
      }
      patchConversationRow(row, conv, state.viewMode === "conversation" && conv.id === state.selectedId);
      if (refs.convItemsWrap.children[i] !== row) {
        refs.convItemsWrap.insertBefore(row, refs.convItemsWrap.children[i] ?? null);
      }
    }
  }

  if (state.nextCursor) {
    refs.loadOlderBtn.textContent = state.loadingMoreConversations ? "Loading..." : "Load older conversations";
    refs.loadOlderBtn.disabled = state.loadingMoreConversations;
    if (refs.listFooterEl.parentElement !== listWrap) {
      listWrap.append(refs.listFooterEl);
    }
  } else {
    refs.listFooterEl.remove();
  }
}

function createConversationRow(refs: WorkspaceRefs, convId: number): HTMLButtonElement {
  const btn = el("button", "conv-item");
  btn.type = "button";
  btn.setAttribute("data-conversation-id", String(convId));
  btn.addEventListener("click", () => refs.handlersRef.current.onSelectConversation(convId));

  const top = el("div", "conv-row-top");
  top.append(el("span", "conv-title"), el("span", "conv-time"));
  const meta = el("div", "conv-meta");
  const preview = el("div", "conv-preview");
  btn.append(top, meta, preview);
  return btn;
}

function patchConversationRow(row: HTMLButtonElement, conv: ConversationSummary, isSelected: boolean): void {
  row.className = isSelected ? "conv-item is-selected" : "conv-item";
  const top = row.children[0] as HTMLElement;
  const meta = row.children[1] as HTMLElement;
  const preview = row.children[2] as HTMLElement;

  (top.children[0] as HTMLElement).textContent = conversationTitle(conv);
  (top.children[1] as HTMLElement).textContent = formatTimestamp(conv.last_message_at ?? conv.started_at);

  meta.replaceChildren();
  if (conv.channel === "telegram") {
    meta.append(el("span", "badge", "Telegram"));
    if (conv.ended_at === null) {
      meta.append(el("span", "badge badge-active", "Live on Telegram"));
    }
  } else if (conv.channel === "email") {
    meta.append(el("span", "badge", "Email"));
  }
  meta.append(
    el("span", undefined, `${conv.message_count} ${conv.message_count === 1 ? "message" : "messages"}`),
  );

  if (conv.preview) {
    preview.textContent = conv.preview;
    preview.hidden = false;
  } else {
    preview.textContent = "";
    preview.hidden = true;
  }
}

function patchWorkspaceView(refs: WorkspaceRefs, state: AppState, user: AuthUser): void {
  refs.userNameEl.textContent = user.display_name || user.login_name;
  refs.split.className = state.mobileReading ? "split-pane is-reading" : "split-pane";

  patchSidebar(refs, state);

  const selected = resolveSelectedConversation(state);

  if (state.viewMode === "none" || (state.viewMode === "conversation" && !selected && !state.loadingMessages && !state.messagesError)) {
    refs.renderedConvKey = "none";
    refs.msgNodes.clear();
    refs.msgEmptyEl.textContent = "Select a conversation to read its transcript or click New conversation.";
    refs.msgListEl.replaceChildren(refs.msgEmptyEl);
    refs.header.remove();
    refs.renameBar.remove();
    refs.earlierWrapEl.remove();
    refs.messagesErrorEl.remove();
    refs.processingEl.remove();
    refs.turnErrorEl.remove();
    refs.readonlyBannerEl.remove();
    refs.composerWrap.remove();
    if (refs.scrollEl.parentElement !== refs.transcriptPane) {
      refs.transcriptPane.append(refs.scrollEl);
    }
    return;
  }

  // Header
  if (refs.header.parentElement !== refs.transcriptPane) {
    refs.transcriptPane.insertBefore(refs.header, refs.transcriptPane.firstChild);
  }
  if (state.viewMode === "draft") {
    refs.titleEl.textContent = "New conversation";
    refs.badgesEl.replaceChildren();
    refs.renameTriggerBtn.remove();
    refs.countEl.textContent = "";
    refs.renameBar.remove();
  } else if (selected) {
    refs.titleEl.textContent = conversationTitle(selected);
    renderExternalBadges(refs.badgesEl, selected);
    const headingWrap = refs.titleEl.parentElement!;
    if (state.renaming) {
      refs.renameTriggerBtn.remove();
    } else if (refs.renameTriggerBtn.parentElement !== headingWrap) {
      headingWrap.append(refs.renameTriggerBtn);
    }
    refs.countEl.textContent = `${selected.message_count} ${selected.message_count === 1 ? "message" : "messages"}`;

    if (state.renaming) {
      if (refs.renameInput.value !== state.renameDraft) {
        refs.renameInput.value = state.renameDraft;
      }
      refs.renameInput.disabled = state.renamePending;
      refs.renameSaveBtn.disabled = state.renamePending;
      refs.renameSaveBtn.textContent = state.renamePending ? "Saving..." : "Save";
      refs.renameCancelBtn.disabled = state.renamePending;
      if (state.renameError) {
        refs.renameErrorEl.textContent = state.renameError;
        if (refs.renameErrorEl.parentElement !== refs.renameBar) {
          refs.renameBar.append(refs.renameErrorEl);
        }
      } else {
        refs.renameErrorEl.remove();
      }
      if (refs.renameBar.parentElement !== refs.transcriptPane) {
        refs.header.after(refs.renameBar);
      }
    } else {
      refs.renameBar.remove();
    }
  } else {
    // Loading deep-linked conversation metadata
    refs.titleEl.textContent = "Loading conversation...";
    refs.badgesEl.replaceChildren();
    refs.renameTriggerBtn.remove();
    refs.countEl.textContent = "";
    refs.renameBar.remove();
  }

  // Transcript scroll & column
  if (refs.scrollEl.parentElement !== refs.transcriptPane) {
    refs.transcriptPane.append(refs.scrollEl);
  }

  if (state.messagesError) {
    refs.messagesErrorEl.textContent = state.messagesError;
    if (refs.messagesErrorEl.parentElement !== refs.colEl) {
      refs.colEl.insertBefore(refs.messagesErrorEl, refs.colEl.firstChild);
    }
  } else {
    refs.messagesErrorEl.remove();
  }

  const nextConvKey = state.viewMode === "draft" ? "draft" : `conv:${state.selectedId ?? 0}`;
  const prevRenderedKey = refs.renderedConvKey;

  if (state.viewMode === "draft") {
    refs.renderedConvKey = nextConvKey;
    refs.earlierWrapEl.remove();
    refs.msgNodes.clear();
    refs.msgEmptyEl.textContent = "Send a message to start a new conversation with Nestor.";
    refs.msgListEl.replaceChildren(refs.msgEmptyEl);
  } else if (state.loadingMessages) {
    refs.renderedConvKey = "";
    refs.earlierWrapEl.remove();
    refs.msgNodes.clear();
    refs.msgEmptyEl.textContent = "Loading transcript...";
    refs.msgListEl.replaceChildren(refs.msgEmptyEl);
  } else {
    refs.renderedConvKey = nextConvKey;
    if (state.hasMoreMessages) {
      refs.earlierBtn.textContent = state.loadingEarlierMessages ? "Loading..." : "Load earlier messages";
      refs.earlierBtn.disabled = state.loadingEarlierMessages;
      if (refs.earlierWrapEl.parentElement !== refs.colEl) {
        refs.colEl.insertBefore(refs.earlierWrapEl, refs.msgListEl);
      }
    } else {
      refs.earlierWrapEl.remove();
    }

    if (prevRenderedKey !== nextConvKey) {
      refs.msgNodes.clear();
      refs.msgListEl.replaceChildren();
    }

    if (state.messages.length === 0 && !state.messagesError) {
      refs.msgNodes.clear();
      refs.msgEmptyEl.textContent = "No messages in this conversation.";
      refs.msgListEl.replaceChildren(refs.msgEmptyEl);
    } else {
      refs.msgEmptyEl.remove();
      const wantedIds = new Set(state.messages.map((m) => m.id));
      for (const [id, node] of refs.msgNodes.entries()) {
        if (!wantedIds.has(id)) {
          node.remove();
          refs.msgNodes.delete(id);
        }
      }
      for (let i = 0; i < state.messages.length; i++) {
        const msg = state.messages[i]!;
        let row = refs.msgNodes.get(msg.id);
        if (!row) {
          row = renderMessageRow(msg);
          refs.msgNodes.set(msg.id, row);
        }
        if (refs.msgListEl.children[i] !== row) {
          refs.msgListEl.insertBefore(row, refs.msgListEl.children[i] ?? null);
        }
      }
    }
  }

  // Processing indicator & out-of-band last_turn_error (app conversations only)
  const isAppConv = state.viewMode === "conversation" && selected?.channel === "app";
  if (isAppConv && selected.active_turn) {
    if (refs.processingEl.parentElement !== refs.colEl) {
      refs.colEl.append(refs.processingEl);
    }
  } else {
    refs.processingEl.remove();
  }

  if (isAppConv && selected.last_turn_error) {
    refs.turnErrorEl.textContent = selected.last_turn_error;
    if (refs.turnErrorEl.parentElement !== refs.colEl) {
      refs.colEl.append(refs.turnErrorEl);
    }
  } else {
    refs.turnErrorEl.remove();
  }

  // Contextual read-only banner ONLY on Telegram and Email transcripts; interactive composer ONLY on draft & app.
  const isExternalReadOnly =
    state.viewMode === "conversation" && (selected?.channel === "telegram" || selected?.channel === "email");
  const showComposer = state.viewMode === "draft" || isAppConv;

  if (isExternalReadOnly) {
    refs.composerWrap.remove();
    if (refs.readonlyBannerEl.parentElement !== refs.transcriptPane) {
      refs.transcriptPane.append(refs.readonlyBannerEl);
    }
  } else if (showComposer) {
    refs.readonlyBannerEl.remove();
    if (state.sendError) {
      refs.sendErrorEl.textContent = state.sendError;
      if (refs.sendErrorEl.parentElement !== refs.composerWrap) {
        refs.composerWrap.insertBefore(refs.sendErrorEl, refs.composerWrap.firstChild);
      }
    } else {
      refs.sendErrorEl.remove();
    }
    if (refs.composerInput.value !== state.composerText) {
      refs.composerInput.value = state.composerText;
    }
    const turnBusy = Boolean(isAppConv && selected?.active_turn);
    refs.composerSendBtn.textContent = state.sendingMessage ? "Sending..." : "Send";
    refs.composerSendBtn.disabled = state.sendingMessage || turnBusy || state.composerText.trim() === "";
    if (refs.composerWrap.parentElement !== refs.transcriptPane) {
      refs.transcriptPane.append(refs.composerWrap);
    }
  } else {
    refs.readonlyBannerEl.remove();
    refs.composerWrap.remove();
  }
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
