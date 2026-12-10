import {
  ApiRequestError,
  UnauthorizedError,
  createApiClient,
  type ApiClient,
  type ConversationMessage,
  type ConversationSummary,
} from "./api";
import { renderApp, type AppState, type ViewHandlers, type WorkspaceViewMode } from "./render";

type RouteTarget = {
  viewMode: WorkspaceViewMode;
  id: number | null;
};

const cleanupSlotKey = "__nestorMountCleanup";

function parseHash(hash: string): RouteTarget {
  if (hash === "#new") {
    return { viewMode: "draft", id: null };
  }
  const m = /^#c\/([1-9][0-9]*)$/.exec(hash);
  if (m) {
    const id = Number(m[1]);
    if (Number.isSafeInteger(id) && id > 0) {
      return { viewMode: "conversation", id };
    }
  }
  return { viewMode: "none", id: null };
}

function setHashQuietly(nextHash: string): void {
  if (typeof window === "undefined") {
    return;
  }
  if (window.location.hash !== nextHash) {
    window.location.hash = nextHash;
  }
}

function newClientMessageId(): string {
  if (typeof globalThis.crypto !== "undefined" && typeof globalThis.crypto.randomUUID === "function") {
    return globalThis.crypto.randomUUID();
  }
  return `msg-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
}

function initialState(): AppState {
  return {
    phase: "loading",
    startupError: "",
    loginError: "",
    loginNotice: "",
    loginPending: false,
    user: null,
    conversations: [],
    nextCursor: "",
    loadingMoreConversations: false,
    listError: "",
    viewMode: "none",
    selectedId: null,
    selectedFallback: null,
    messages: [],
    hasMoreMessages: false,
    nextBeforeId: 0,
    loadingMessages: false,
    loadingEarlierMessages: false,
    messagesError: "",
    composerText: "",
    sendingMessage: false,
    sendError: "",
    renaming: false,
    renameDraft: "",
    renamePending: false,
    renameError: "",
    mobileReading: false,
  };
}

function mergePrependedMessages(
  older: ConversationMessage[],
  existing: ConversationMessage[],
): ConversationMessage[] {
  const seen = new Set(older.map((m) => m.id));
  const tail = existing.filter((m) => !seen.has(m.id));
  return [...older, ...tail];
}

function mergeAppendedMessages(
  existing: ConversationMessage[],
  newer: ConversationMessage[],
): ConversationMessage[] {
  if (newer.length === 0) {
    return existing;
  }
  const seen = new Set(existing.map((m) => m.id));
  const extra = newer.filter((m) => !seen.has(m.id));
  if (extra.length === 0) {
    return existing;
  }
  return [...existing, ...extra];
}

function sanitizeRenameInput(raw: string): string {
  return raw
    .replace(/[\u0000-\u001F\u007F]/g, " ")
    .trim()
    .replace(/\s+/g, " ");
}

export async function mountApp(
  root: HTMLElement,
  fetchFn: typeof fetch = window.fetch.bind(window),
): Promise<void> {
  if (typeof window !== "undefined") {
    const winRecord = window as unknown as Record<string, (() => void) | undefined>;
    winRecord[cleanupSlotKey]?.();
  }

  const api: ApiClient = createApiClient(fetchFn);
  let state = initialState();
  let selectionSeq = 0;
  let pollTimer: ReturnType<typeof setTimeout> | null = null;
  let pollInFlight = false;
  let fallbackTitlePolls = 0;
  let draftClientMessageId = newClientMessageId();
  let disposed = false;

  function clearPollTimer(): void {
    if (pollTimer !== null) {
      clearTimeout(pollTimer);
      pollTimer = null;
    }
  }

  function currentSelected(): ConversationSummary | null {
    if (state.viewMode !== "conversation" || state.selectedId === null) {
      return null;
    }
    return state.conversations.find((c) => c.id === state.selectedId) ?? state.selectedFallback;
  }

  function applyConversationUpdate(updated: ConversationSummary, prependIfMissing = false): void {
    const idx = state.conversations.findIndex((c) => c.id === updated.id);
    let nextConversations = state.conversations;
    if (idx >= 0) {
      nextConversations = [...state.conversations];
      nextConversations[idx] = updated;
    } else if (prependIfMissing) {
      nextConversations = [updated, ...state.conversations];
    }

    const nextFallback =
      state.selectedId === updated.id
        ? idx >= 0
          ? null
          : updated
        : state.selectedFallback;

    state = {
      ...state,
      conversations: nextConversations,
      selectedFallback: nextFallback,
    };
  }

  function shouldPoll(): boolean {
    if (
      disposed ||
      state.phase !== "signed_in" ||
      state.viewMode !== "conversation" ||
      state.selectedId === null ||
      state.loadingMessages
    ) {
      return false;
    }
    const sel = currentSelected();
    if (!sel || sel.channel !== "app") {
      return false;
    }
    return Boolean(sel.active_turn) || (sel.title_source === "fallback" && fallbackTitlePolls < 10);
  }

  function schedulePoll(): void {
    clearPollTimer();
    if (!shouldPoll()) {
      return;
    }
    const hidden = typeof document !== "undefined" && document.visibilityState === "hidden";
    const delayMs = hidden ? 3000 : 1000;
    pollTimer = setTimeout(() => {
      pollTimer = null;
      void runDeltaPoll();
    }, delayMs);
  }

  async function runDeltaPoll(): Promise<void> {
    if (pollInFlight || !shouldPoll() || state.selectedId === null) {
      return;
    }
    const convId = state.selectedId;
    const seq = selectionSeq;
    const beforeSel = currentSelected();
    const afterId =
      state.messages.length > 0 ? state.messages[state.messages.length - 1]!.id : 0;

    if (beforeSel && !beforeSel.active_turn && beforeSel.title_source === "fallback") {
      fallbackTitlePolls++;
    }

    pollInFlight = true;
    try {
      const page = await api.listMessages(convId, 0, 50, afterId);
      if (disposed || state.phase !== "signed_in" || seq !== selectionSeq || state.selectedId !== convId) {
        return;
      }
      if (page.conversation) {
        applyConversationUpdate(page.conversation, false);
      }
      const nextMsgs = mergeAppendedMessages(state.messages, page.messages);
      if (nextMsgs !== state.messages || page.conversation) {
        state = {
          ...state,
          messages: nextMsgs,
          messagesError: "",
        };
        draw();
      }
    } catch (err) {
      if (disposed) {
        return;
      }
      if (err instanceof UnauthorizedError) {
        resetToLogin("Your session expired. Sign in again.");
        return;
      }
      if (seq === selectionSeq && state.selectedId === convId) {
        state = {
          ...state,
          messagesError: err instanceof Error ? err.message : "Unable to refresh messages.",
        };
        draw();
      }
    } finally {
      pollInFlight = false;
      if (!disposed && state.phase === "signed_in" && seq === selectionSeq && state.selectedId === convId) {
        schedulePoll();
      }
    }
  }

  function draw(): void {
    if (disposed) {
      return;
    }
    renderApp(root, state, handlers);
  }

  function resetToLogin(notice = ""): void {
    clearPollTimer();
    selectionSeq++;
    state = {
      ...initialState(),
      phase: "login",
      loginNotice: notice,
    };
    root.replaceChildren();
    draw();
  }

  function handleSignedInError(err: unknown, assign: (msg: string) => void): boolean {
    if (err instanceof UnauthorizedError) {
      resetToLogin("Your session expired. Sign in again.");
      return true;
    }
    const msg = err instanceof Error ? err.message : "Unexpected error";
    assign(msg);
    draw();
    return false;
  }

  function enterDraftMode(updateHash = true): void {
    clearPollTimer();
    selectionSeq++;
    draftClientMessageId = newClientMessageId();
    fallbackTitlePolls = 0;
    state = {
      ...state,
      viewMode: "draft",
      selectedId: null,
      selectedFallback: null,
      messages: [],
      hasMoreMessages: false,
      nextBeforeId: 0,
      loadingMessages: false,
      loadingEarlierMessages: false,
      messagesError: "",
      composerText: "",
      sendingMessage: false,
      sendError: "",
      renaming: false,
      renameDraft: "",
      renamePending: false,
      renameError: "",
      mobileReading: true,
    };
    if (updateHash) {
      setHashQuietly("#new");
    }
    draw();
  }

  async function openConversation(id: number, updateHash = true): Promise<void> {
    clearPollTimer();
    const seq = ++selectionSeq;
    fallbackTitlePolls = 0;
    const existing = state.conversations.find((c) => c.id === id) ?? null;
    state = {
      ...state,
      viewMode: "conversation",
      selectedId: id,
      selectedFallback: existing ? null : state.selectedFallback?.id === id ? state.selectedFallback : null,
      messages: [],
      hasMoreMessages: false,
      nextBeforeId: 0,
      loadingMessages: true,
      loadingEarlierMessages: false,
      messagesError: "",
      composerText: "",
      sendingMessage: false,
      sendError: "",
      renaming: false,
      renameDraft: "",
      renamePending: false,
      renameError: "",
      mobileReading: true,
    };
    if (updateHash) {
      setHashQuietly(`#c/${id}`);
    }
    draw();

    try {
      const page = await api.listMessages(id, 0, 50, 0);
      if (disposed || state.phase !== "signed_in" || seq !== selectionSeq) {
        return;
      }
      let conv = page.conversation ?? state.conversations.find((c) => c.id === id) ?? null;
      if (!conv) {
        conv = await api.getConversation(id);
        if (disposed || state.phase !== "signed_in" || seq !== selectionSeq) {
          return;
        }
      }
      if (conv) {
        applyConversationUpdate(conv, false);
      }
      state = {
        ...state,
        messages: page.messages,
        hasMoreMessages: page.has_more,
        nextBeforeId: page.next_before_id,
        loadingMessages: false,
        messagesError: "",
      };
      draw();
      schedulePoll();
    } catch (err) {
      if (disposed) {
        return;
      }
      if (seq !== selectionSeq && !(err instanceof UnauthorizedError)) {
        return;
      }
      handleSignedInError(err, (msg) => {
        state = { ...state, loadingMessages: false, messagesError: msg };
      });
    }
  }

  async function restoreRouteAfterAuth(initialRoute: RouteTarget): Promise<void> {
    const tasks: Array<Promise<void>> = [loadFirstConversations()];
    if (initialRoute.viewMode === "draft") {
      enterDraftMode(false);
    } else if (initialRoute.viewMode === "conversation" && initialRoute.id !== null) {
      tasks.push(openConversation(initialRoute.id, false));
    }
    await Promise.all(tasks);
  }

  async function loadInitialSession(): Promise<void> {
    const initialRoute =
      typeof window !== "undefined" ? parseHash(window.location.hash) : { viewMode: "none" as const, id: null };
    state = { ...initialState(), phase: "loading" };
    draw();
    try {
      const user = await api.getMe();
      if (disposed) {
        return;
      }
      state = {
        ...initialState(),
        phase: "signed_in",
        user,
      };
      draw();
      await restoreRouteAfterAuth(initialRoute);
    } catch (err) {
      if (disposed) {
        return;
      }
      if (err instanceof UnauthorizedError) {
        resetToLogin();
        return;
      }
      state = {
        ...initialState(),
        phase: "startup_error",
        startupError: err instanceof Error ? err.message : "Unable to reach Nestor.",
      };
      draw();
    }
  }

  async function loadFirstConversations(): Promise<void> {
    try {
      const page = await api.listConversations("", 30);
      if (disposed || state.phase !== "signed_in") {
        return;
      }
      state = {
        ...state,
        conversations: page.conversations,
        nextCursor: page.next_cursor,
        listError: "",
      };
      // If a deep-linked conversation is now present in page 1, drop fallback duplicate.
      if (state.selectedId !== null && state.conversations.some((c) => c.id === state.selectedId)) {
        state = { ...state, selectedFallback: null };
      }
      draw();
      schedulePoll();
    } catch (err) {
      if (disposed) {
        return;
      }
      handleSignedInError(err, (msg) => {
        state = { ...state, listError: msg };
      });
    }
  }

  const onHashChange = (): void => {
    if (disposed || state.phase !== "signed_in") {
      return;
    }
    const route = parseHash(window.location.hash);
    if (route.viewMode === "draft") {
      if (state.viewMode !== "draft") {
        enterDraftMode(false);
      }
      return;
    }
    if (route.viewMode === "conversation" && route.id !== null) {
      if (state.viewMode !== "conversation" || state.selectedId !== route.id) {
        void openConversation(route.id, false);
      }
      return;
    }
    if (state.viewMode !== "none") {
      clearPollTimer();
      selectionSeq++;
      state = {
        ...state,
        viewMode: "none",
        selectedId: null,
        selectedFallback: null,
        messages: [],
        renaming: false,
        mobileReading: false,
      };
      draw();
    }
  };

  const onVisibilityChange = (): void => {
    if (disposed || state.phase !== "signed_in") {
      return;
    }
    if (typeof document !== "undefined" && document.visibilityState === "visible" && shouldPoll()) {
      void runDeltaPoll();
    } else if (shouldPoll()) {
      schedulePoll();
    }
  };

  if (typeof window !== "undefined") {
    window.addEventListener("hashchange", onHashChange);
    const winRecord = window as unknown as Record<string, (() => void) | undefined>;
    winRecord[cleanupSlotKey] = () => {
      disposed = true;
      clearPollTimer();
      window.removeEventListener("hashchange", onHashChange);
      if (typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onVisibilityChange);
      }
    };
  }
  if (typeof document !== "undefined") {
    document.addEventListener("visibilitychange", onVisibilityChange);
  }

  const handlers: ViewHandlers = {
    onRetryStartup() {
      void loadInitialSession();
    },

    onLogin(loginName: string, password: string) {
      if (state.loginPending) {
        return;
      }
      if (loginName.trim() === "" || password === "") {
        state = { ...state, loginError: "Enter both login name and password." };
        draw();
        return;
      }
      state = { ...state, loginPending: true, loginError: "", loginNotice: "" };
      draw();
      void (async () => {
        try {
          const user = await api.login(loginName, password);
          if (disposed) {
            return;
          }
          const route =
            typeof window !== "undefined" ? parseHash(window.location.hash) : { viewMode: "none" as const, id: null };
          state = {
            ...initialState(),
            phase: "signed_in",
            user,
          };
          draw();
          await restoreRouteAfterAuth(route);
        } catch (err) {
          if (disposed) {
            return;
          }
          const msg =
            err instanceof ApiRequestError
              ? err.message
              : "Unable to sign in. Please try again.";
          state = {
            ...state,
            phase: "login",
            loginPending: false,
            loginError: msg,
          };
          draw();
        }
      })();
    },

    onLogout() {
      clearPollTimer();
      void (async () => {
        try {
          await api.logout();
        } catch {
          // Clear client state even if session already expired or network failed.
        }
        if (!disposed) {
          resetToLogin();
        }
      })();
    },

    onStartNewConversation() {
      enterDraftMode(true);
    },

    onSelectConversation(id: number) {
      void openConversation(id, true);
    },

    onLoadOlderConversations() {
      if (state.loadingMoreConversations || !state.nextCursor) {
        return;
      }
      const cursor = state.nextCursor;
      state = { ...state, loadingMoreConversations: true, listError: "" };
      draw();
      void (async () => {
        try {
          const page = await api.listConversations(cursor, 30);
          if (disposed || state.phase !== "signed_in") {
            return;
          }
          const seen = new Set(state.conversations.map((c) => c.id));
          const extra = page.conversations.filter((c) => !seen.has(c.id));
          state = {
            ...state,
            conversations: [...state.conversations, ...extra],
            nextCursor: page.next_cursor,
            loadingMoreConversations: false,
          };
          draw();
        } catch (err) {
          if (!disposed) {
            handleSignedInError(err, (msg) => {
              state = { ...state, loadingMoreConversations: false, listError: msg };
            });
          }
        }
      })();
    },

    onLoadEarlierMessages() {
      if (
        state.loadingEarlierMessages ||
        !state.hasMoreMessages ||
        state.selectedId === null ||
        state.nextBeforeId <= 0
      ) {
        return;
      }
      const convId = state.selectedId;
      const beforeId = state.nextBeforeId;
      const seq = selectionSeq;
      state = { ...state, loadingEarlierMessages: true, messagesError: "" };
      draw();
      void (async () => {
        try {
          const page = await api.listMessages(convId, beforeId, 50, 0);
          if (disposed || state.phase !== "signed_in" || seq !== selectionSeq || state.selectedId !== convId) {
            return;
          }
          state = {
            ...state,
            messages: mergePrependedMessages(page.messages, state.messages),
            hasMoreMessages: page.has_more,
            nextBeforeId: page.next_before_id,
            loadingEarlierMessages: false,
          };
          draw();
        } catch (err) {
          if (disposed) {
            return;
          }
          if (seq !== selectionSeq && !(err instanceof UnauthorizedError)) {
            return;
          }
          handleSignedInError(err, (msg) => {
            state = { ...state, loadingEarlierMessages: false, messagesError: msg };
          });
        }
      })();
    },

    onComposerInput(value: string) {
      state = {
        ...state,
        composerText: value,
        sendError: value.trim() !== "" ? "" : state.sendError,
      };
      draw();
    },

    onSendMessage(value?: string) {
      if (state.sendingMessage) {
        return;
      }
      if (value !== undefined && value !== state.composerText) {
        state = { ...state, composerText: value };
      }
      const text = state.composerText.trim();
      if (text === "") {
        return;
      }

      if (state.viewMode === "draft") {
        const clientId = draftClientMessageId;
        const seq = ++selectionSeq;
        state = { ...state, sendingMessage: true, sendError: "" };
        draw();

        void (async () => {
          try {
            const res = await api.createConversation(text, clientId);
            if (disposed || state.phase !== "signed_in" || seq !== selectionSeq) {
              return;
            }
            draftClientMessageId = newClientMessageId();
            fallbackTitlePolls = 0;
            state = {
              ...state,
              viewMode: "conversation",
              selectedId: res.conversation.id,
              messages: [res.user_message],
              hasMoreMessages: false,
              nextBeforeId: 0,
              loadingMessages: false,
              messagesError: "",
              composerText: "",
              sendingMessage: false,
              sendError: "",
              mobileReading: true,
            };
            applyConversationUpdate(res.conversation, true);
            setHashQuietly(`#c/${res.conversation.id}`);
            draw();
            schedulePoll();
          } catch (err) {
            if (disposed) {
              return;
            }
            handleSignedInError(err, (msg) => {
              state = { ...state, sendingMessage: false, sendError: msg };
            });
          }
        })();
        return;
      }

      if (state.viewMode !== "conversation" || state.selectedId === null) {
        return;
      }
      const sel = currentSelected();
      if (!sel || sel.channel !== "app" || sel.active_turn) {
        return;
      }
      const convId = state.selectedId;
      const seq = selectionSeq;
      state = { ...state, sendingMessage: true, sendError: "" };
      draw();

      void (async () => {
        try {
          const res = await api.sendMessage(convId, text, newClientMessageId());
          if (disposed || state.phase !== "signed_in" || seq !== selectionSeq || state.selectedId !== convId) {
            return;
          }
          applyConversationUpdate(res.conversation, false);
          state = {
            ...state,
            messages: mergeAppendedMessages(state.messages, [res.user_message]),
            composerText: "",
            sendingMessage: false,
            sendError: "",
          };
          draw();
          schedulePoll();
        } catch (err) {
          if (disposed) {
            return;
          }
          if (seq !== selectionSeq && !(err instanceof UnauthorizedError)) {
            return;
          }
          handleSignedInError(err, (msg) => {
            state = { ...state, sendingMessage: false, sendError: msg };
          });
        }
      })();
    },

    onStartRename() {
      const sel = currentSelected();
      if (!sel) {
        return;
      }
      state = {
        ...state,
        renaming: true,
        renameDraft: sel.title,
        renamePending: false,
        renameError: "",
      };
      draw();
      root.querySelector<HTMLInputElement>("input.rename-input")?.focus();
    },

    onRenameInput(value: string) {
      state = {
        ...state,
        renameDraft: value,
        renameError: value.trim() !== "" ? "" : state.renameError,
      };
      draw();
    },

    onSubmitRename(value?: string) {
      if (state.renamePending || state.viewMode !== "conversation" || state.selectedId === null) {
        return;
      }
      const convId = state.selectedId;
      if (value !== undefined && value !== state.renameDraft) {
        state = { ...state, renameDraft: value };
      }
      const cleaned = sanitizeRenameInput(state.renameDraft);
      if (cleaned === "") {
        state = { ...state, renameError: "Title cannot be empty." };
        draw();
        return;
      }
      if ([...cleaned].length > 120) {
        state = { ...state, renameError: "Title must be 120 characters or fewer." };
        draw();
        return;
      }

      const seq = selectionSeq;
      state = { ...state, renamePending: true, renameError: "" };
      draw();

      void (async () => {
        try {
          const updated = await api.renameConversation(convId, cleaned);
          if (disposed || state.phase !== "signed_in") {
            return;
          }
          applyConversationUpdate(updated, false);
          if (seq === selectionSeq && state.selectedId === convId) {
            state = {
              ...state,
              renaming: false,
              renameDraft: "",
              renamePending: false,
              renameError: "",
            };
          }
          draw();
        } catch (err) {
          if (disposed) {
            return;
          }
          handleSignedInError(err, (msg) => {
            state = { ...state, renamePending: false, renameError: msg };
          });
        }
      })();
    },

    onCancelRename() {
      state = {
        ...state,
        renaming: false,
        renameDraft: "",
        renamePending: false,
        renameError: "",
      };
      draw();
    },

    onBackToList() {
      state = { ...state, mobileReading: false };
      draw();
    },
  };

  await loadInitialSession();
}

if (typeof document !== "undefined") {
  const start = () => {
    const appRoot = document.getElementById("app");
    if (appRoot) {
      void mountApp(appRoot);
    }
  };
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", start, { once: true });
  } else {
    start();
  }
}
