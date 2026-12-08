import {
  ApiRequestError,
  UnauthorizedError,
  createApiClient,
  type ApiClient,
  type ConversationMessage,
} from "./api";
import { renderApp, type AppState, type ViewHandlers } from "./render";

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
    selectedId: null,
    messages: [],
    hasMoreMessages: false,
    nextBeforeId: 0,
    loadingMessages: false,
    loadingEarlierMessages: false,
    messagesError: "",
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

export async function mountApp(
  root: HTMLElement,
  fetchFn: typeof fetch = window.fetch.bind(window),
): Promise<void> {
  const api: ApiClient = createApiClient(fetchFn);
  let state = initialState();
  let selectionSeq = 0;

  function draw(): void {
    renderApp(root, state, handlers);
  }

  function resetToLogin(notice = ""): void {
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

  async function loadInitialSession(): Promise<void> {
    state = { ...initialState(), phase: "loading" };
    draw();
    try {
      const user = await api.getMe();
      state = {
        ...initialState(),
        phase: "signed_in",
        user,
      };
      draw();
      await loadFirstConversations();
    } catch (err) {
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
      if (state.phase !== "signed_in") {
        return;
      }
      state = {
        ...state,
        conversations: page.conversations,
        nextCursor: page.next_cursor,
        listError: "",
      };
      draw();
    } catch (err) {
      handleSignedInError(err, (msg) => {
        state = { ...state, listError: msg };
      });
    }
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
          state = {
            ...initialState(),
            phase: "signed_in",
            user,
          };
          draw();
          await loadFirstConversations();
        } catch (err) {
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
      void (async () => {
        try {
          await api.logout();
        } catch {
          // Clear client state even if session already expired or network failed.
        }
        resetToLogin();
      })();
    },

    onSelectConversation(id: number) {
      const seq = ++selectionSeq;
      state = {
        ...state,
        selectedId: id,
        messages: [],
        hasMoreMessages: false,
        nextBeforeId: 0,
        loadingMessages: true,
        loadingEarlierMessages: false,
        messagesError: "",
        mobileReading: true,
      };
      draw();
      void (async () => {
        try {
          const page = await api.listMessages(id, 0, 50);
          if (state.phase !== "signed_in" || seq !== selectionSeq) {
            return;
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
        } catch (err) {
          if (seq !== selectionSeq && !(err instanceof UnauthorizedError)) {
            return;
          }
          handleSignedInError(err, (msg) => {
            state = { ...state, loadingMessages: false, messagesError: msg };
          });
        }
      })();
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
          if (state.phase !== "signed_in") {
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
          handleSignedInError(err, (msg) => {
            state = { ...state, loadingMoreConversations: false, listError: msg };
          });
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
          const page = await api.listMessages(convId, beforeId, 50);
          if (state.phase !== "signed_in" || seq !== selectionSeq || state.selectedId !== convId) {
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
          if (seq !== selectionSeq && !(err instanceof UnauthorizedError)) {
            return;
          }
          handleSignedInError(err, (msg) => {
            state = { ...state, loadingEarlierMessages: false, messagesError: msg };
          });
        }
      })();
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
