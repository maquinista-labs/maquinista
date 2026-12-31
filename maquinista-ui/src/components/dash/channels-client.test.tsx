import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Channel } from "@/lib/types";
import { ChannelsClient } from "./channels-client";

const { push, toastError } = vi.hoisted(() => ({
  push: vi.fn(),
  toastError: vi.fn(),
}));

vi.mock("next/navigation", () => ({
  useRouter: () => ({ push }),
}));
vi.mock("@/lib/sse", () => ({ useDashStream: () => undefined }));
vi.mock("sonner", () => ({
  toast: { error: toastError, success: vi.fn() },
}));

function renderWithQuery(ui: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>{ui}</QueryClientProvider>,
  );
}

function response(status: number, body: unknown): Response {
  const raw = JSON.stringify(body);
  return {
    ok: status >= 200 && status < 300,
    status,
    text: async () => raw,
    json: async () => body,
  } as unknown as Response;
}

function mockCreate(postResponse: Response) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: string, init?: RequestInit) =>
      init?.method === "POST"
        ? postResponse
        : response(200, { channels: [] }),
    ),
  );
}

function channel(partial: Partial<Channel> = {}): Channel {
  return {
    id: "11111111-1111-1111-1111-111111111111",
    slug: "launch-room",
    name: "Launch Room",
    kind: "channel",
    description: "",
    created_by: "operator",
    archived_at: null,
    created_at: "2026-12-18T09:00:00Z",
    updated_at: "2026-12-18T09:00:00Z",
    members: [],
    member_count: 0,
    joined: true,
    ...partial,
  };
}

beforeEach(() => {
  push.mockReset();
  toastError.mockReset();
  mockCreate(response(409, { error: "channel_slug_taken" }));
});

describe("ChannelsClient", () => {
  it("keeps a failed create visible inline with the HTTP status and body", async () => {
    renderWithQuery(<ChannelsClient initialChannels={[]} agents={[]} />);

    fireEvent.click(screen.getByTestId("channel-create-trigger"));
    fireEvent.change(screen.getByTestId("channel-name-input"), {
      target: { value: "Launch Room" },
    });
    fireEvent.click(screen.getByTestId("channel-create-submit"));

    const alert = await screen.findByTestId("channel-create-error");
    expect(alert).toHaveTextContent("HTTP 409: channel_slug_taken");
    await waitFor(() =>
      expect(toastError).toHaveBeenCalledWith(
        "create channel failed: HTTP 409: channel_slug_taken",
      ),
    );
    expect(push).not.toHaveBeenCalled();
  });

  it("names gateway drift when POST /channels is missing", async () => {
    mockCreate(response(404, { error: "not found" }));
    renderWithQuery(<ChannelsClient initialChannels={[]} agents={[]} />);

    fireEvent.click(screen.getByTestId("channel-create-trigger"));
    fireEvent.change(screen.getByTestId("channel-name-input"), {
      target: { value: "Launch Room" },
    });
    fireEvent.click(screen.getByTestId("channel-create-submit"));

    const alert = await screen.findByTestId("channel-create-error");
    expect(alert).toHaveTextContent(
      "HTTP 404: not found (gateway does not expose POST /channels; redeploy the gateway)",
    );
    expect(push).not.toHaveBeenCalled();
  });

  it("creates a channel and redirects to its slug", async () => {
    mockCreate(response(201, { channel: channel() }));
    renderWithQuery(<ChannelsClient initialChannels={[]} agents={[]} />);

    fireEvent.click(screen.getByTestId("channel-create-trigger"));
    fireEvent.change(screen.getByTestId("channel-name-input"), {
      target: { value: "Launch Room" },
    });
    fireEvent.click(screen.getByTestId("channel-create-submit"));

    await waitFor(() =>
      expect(push).toHaveBeenCalledWith("/channels/launch-room"),
    );
    expect(screen.queryByTestId("channel-create-error")).toBeNull();
    expect(toastError).not.toHaveBeenCalled();
  });
});
