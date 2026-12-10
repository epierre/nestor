export interface AuthUser {
  id: number;
  display_name: string;
  login_name: string;
}

export type ConversationChannel = "telegram" | "email" | "app";

export interface ConversationSummary {
  id: number;
  channel: ConversationChannel;
  title: string;
  title_source?: string;
  preview: string;
  message_count: number;
  started_at: string;
  ended_at: string | null;
  last_message_at: string | null;
  active_turn?: boolean;
  last_turn_error?: string;
}

export interface ConversationsPage {
  conversations: ConversationSummary[];
  next_cursor: string;
}

export interface ConversationMessage {
  id: number;
  role: "user" | "assistant" | "tool" | "system";
  kind: "message" | "synthetic_trigger" | "email_data" | "approval_status";
  content: string;
  created_at: string;
}

export interface MessagesPage {
  conversation?: ConversationSummary;
  messages: ConversationMessage[];
  has_more: boolean;
  next_before_id: number;
}

export interface ConversationMutationResult {
  conversation: ConversationSummary;
  user_message: ConversationMessage;
}

export class UnauthorizedError extends Error {
  constructor(message = "authentication required") {
    super(message);
    this.name = "UnauthorizedError";
  }
}

export class ApiRequestError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "ApiRequestError";
    this.status = status;
    this.code = code;
  }
}

interface ErrorEnvelope {
  error?: {
    code?: string;
    message?: string;
  };
}

export interface ApiClient {
  getMe(): Promise<AuthUser>;
  login(loginName: string, password: string): Promise<AuthUser>;
  logout(): Promise<void>;
  listConversations(cursor?: string, limit?: number): Promise<ConversationsPage>;
  getConversation(id: number): Promise<ConversationSummary>;
  listMessages(id: number, beforeId?: number, limit?: number, afterId?: number): Promise<MessagesPage>;
  createConversation(message: string, clientMessageId?: string): Promise<ConversationMutationResult>;
  sendMessage(id: number, message: string, clientMessageId?: string): Promise<ConversationMutationResult>;
  renameConversation(id: number, title: string): Promise<ConversationSummary>;
}

export function createApiClient(fetchFn: typeof fetch): ApiClient {
  async function requestJSON<T>(
    url: string,
    init: RequestInit = {},
    treat401AsUnauthorized = true,
  ): Promise<T> {
    const resp = await fetchFn(url, {
      ...init,
      credentials: "same-origin",
    });

    let body: unknown = null;
    const text = await resp.text();
    if (text.length > 0) {
      try {
        body = JSON.parse(text) as unknown;
      } catch {
        body = null;
      }
    }

    if (!resp.ok) {
      const env = (body ?? {}) as ErrorEnvelope;
      const code = env.error?.code ?? "http_error";
      const message = env.error?.message ?? `Request failed (${resp.status})`;
      if (resp.status === 401 && treat401AsUnauthorized) {
        throw new UnauthorizedError(message);
      }
      throw new ApiRequestError(resp.status, code, message);
    }
    return body as T;
  }

  return {
    async getMe(): Promise<AuthUser> {
      const data = await requestJSON<{ user: AuthUser }>("/api/auth/me", { method: "GET" });
      return data.user;
    },

    async login(loginName: string, password: string): Promise<AuthUser> {
      const data = await requestJSON<{ user: AuthUser }>(
        "/api/auth/login",
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ login_name: loginName, password }),
        },
        false,
      );
      return data.user;
    },

    async logout(): Promise<void> {
      await requestJSON<{ ok: boolean }>(
        "/api/auth/logout",
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({}),
        },
        false,
      );
    },

    async listConversations(cursor = "", limit = 30): Promise<ConversationsPage> {
      const params = new URLSearchParams({ limit: String(limit) });
      if (cursor) {
        params.set("cursor", cursor);
      }
      return requestJSON<ConversationsPage>(`/api/conversations?${params.toString()}`, {
        method: "GET",
      });
    },

    async getConversation(id: number): Promise<ConversationSummary> {
      const data = await requestJSON<{ conversation: ConversationSummary }>(
        `/api/conversations/${encodeURIComponent(String(id))}`,
        { method: "GET" },
      );
      return data.conversation;
    },

    async listMessages(id: number, beforeId = 0, limit = 50, afterId = 0): Promise<MessagesPage> {
      const params = new URLSearchParams({ limit: String(limit) });
      if (afterId > 0) {
        params.set("after_id", String(afterId));
      } else if (beforeId > 0) {
        params.set("before_id", String(beforeId));
      }
      return requestJSON<MessagesPage>(
        `/api/conversations/${encodeURIComponent(String(id))}/messages?${params.toString()}`,
        { method: "GET" },
      );
    },

    async createConversation(message: string, clientMessageId = ""): Promise<ConversationMutationResult> {
      const payload: { message: string; client_message_id?: string } = { message };
      if (clientMessageId !== "") {
        payload.client_message_id = clientMessageId;
      }
      return requestJSON<ConversationMutationResult>("/api/conversations", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
    },

    async sendMessage(id: number, message: string, clientMessageId = ""): Promise<ConversationMutationResult> {
      const payload: { message: string; client_message_id?: string } = { message };
      if (clientMessageId !== "") {
        payload.client_message_id = clientMessageId;
      }
      return requestJSON<ConversationMutationResult>(
        `/api/conversations/${encodeURIComponent(String(id))}/messages`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        },
      );
    },

    async renameConversation(id: number, title: string): Promise<ConversationSummary> {
      const data = await requestJSON<{ conversation: ConversationSummary }>(
        `/api/conversations/${encodeURIComponent(String(id))}`,
        {
          method: "PATCH",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ title }),
        },
      );
      return data.conversation;
    },
  };
}
