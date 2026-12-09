import type { Schema } from "../contract.js";
import type { AdminContext } from "./context.js";

export type TelegramConfig = {
  enabled: boolean;
  apiId: number;
  storageDirectory: string;
  allowedUserIds: number[];
  siteBaseUrl: string;
  maxFileSizeBytes: number;
  downloadThreads: number;
  maxPendingJobs: number;
  fetchTimeoutSeconds: number;
  uploadDriveId: string;
  uploadDirectory: string;
  acceptExternalLinks?: boolean;
};

export type YTDLPConfig = Schema<"YTDLPConfig">;
export type YTDLPCookieEntry = Schema<"YTDLPCookieEntry">;
export type YTDLPStatus = Schema<"YTDLPStatus">;
export type YTDLPUpdateCheck = Schema<"YTDLPUpdateCheck">;
export type YTDLPUpdateResult = Schema<"YTDLPUpdateResult">;

export type TelegramStatus = {
  enabled: boolean;
  connection: {
    enabled: boolean;
    state: string;
    botId: string;
    username: string;
    error: string;
    lastConnected: string;
    lastMessage: string;
    cacheAvailableBytes: number;
    notificationFailures: number;
    config: TelegramConfig;
  };
};

export type ImportJob = Schema<"ImportJobDTO">;

export function createAdminTelegramClient({ request }: AdminContext) {
  const getTelegramAvailability = (signal?: AbortSignal) =>
    request<{ enabled: boolean }>("/telegram/availability", { signal });

  const getTelegramStatus = (signal?: AbortSignal) =>
    request<TelegramStatus>("/telegram/status", { signal });

  const testTelegram = () => request<{ username: string }>("/telegram/test", { method: "POST" });

  const resumeTelegram = () => request<void>("/telegram/resume", { method: "POST" });

  const listTelegramImports = (limit: number, signal?: AbortSignal) =>
    request<ImportJob[]>(
      `/import-jobs?${new URLSearchParams({ source: "telegram", limit: String(limit) })}`,
      { signal }
    );

  const listImportJobs = (
    options: { source?: "telegram" | "http" | "ytdlp"; state?: string; limit?: number; before?: string } = {},
    signal?: AbortSignal
  ) => {
    const query = new URLSearchParams();
    if (options.source) query.set("source", options.source);
    if (options.state) query.set("state", options.state);
    if (options.limit !== undefined) query.set("limit", String(options.limit));
    if (options.before) query.set("before", options.before);
    const qs = query.toString();
    return request<ImportJob[]>(qs ? `/import-jobs?${qs}` : "/import-jobs", { signal });
  };

  const cancelImport = (id: string) =>
    request<ImportJob>(`/import-jobs/${encodeURIComponent(id)}/cancel`, { method: "POST" });

  const retryImport = (id: string) =>
    request<void>(`/import-jobs/${encodeURIComponent(id)}/retry`, { method: "POST" });

  const getYTDLPStatus = (signal?: AbortSignal) =>
    request<YTDLPStatus>("/ytdlp/status", { signal });

  const checkYTDLPUpdate = (signal?: AbortSignal) =>
    request<YTDLPUpdateCheck>("/ytdlp/update/check", { signal });

  const updateYTDLP = () =>
    request<YTDLPUpdateResult>("/ytdlp/update", { method: "POST" });

  const saveYTDLPCookie = (domain: string, content: string) =>
    request<YTDLPCookieEntry>(`/ytdlp/cookies/${encodeURIComponent(domain)}`, {
      method: "PUT",
      body: JSON.stringify({ content }),
    });

  const deleteYTDLPCookie = (domain: string) =>
    request<void>(`/ytdlp/cookies/${encodeURIComponent(domain)}`, { method: "DELETE" });

  return {
    getTelegramAvailability,
    getTelegramStatus,
    testTelegram,
    resumeTelegram,
    listTelegramImports,
    listImportJobs,
    cancelImport,
    retryImport,
    getYTDLPStatus,
    checkYTDLPUpdate,
    updateYTDLP,
    saveYTDLPCookie,
    deleteYTDLPCookie,
  };
}
