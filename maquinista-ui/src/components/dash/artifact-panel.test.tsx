import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { Artifact } from "@/lib/types";
import { ArtifactPanel } from "./artifact-panel";

function renderWithQuery(ui: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>{ui}</QueryClientProvider>,
  );
}

const row: Artifact = {
  id: "art-1",
  agent_id: "atlas",
  slug: "twin-lab",
  hosted_slug: "twin-lab--atlas",
  title: "Twin Lab",
  sha256: "abc",
  bytes: 2048,
  url_stub: "/hosted/twin-lab--atlas",
  hosting_enabled: false,
  contract: "artifact/v1",
  created_at: "2026-12-18T09:00:00Z",
  updated_at: "2026-12-18T09:00:00Z",
};

afterEach(() => {
  vi.restoreAllMocks();
});

describe("ArtifactPanel", () => {
  it("renders the empty viewer-first state", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ artifacts: [] }), { status: 200 }),
    );
    renderWithQuery(<ArtifactPanel agentId="atlas" />);
    await waitFor(() =>
      expect(screen.getByTestId("artifact-empty")).toHaveTextContent(
        "No artifacts published yet",
      ),
    );
  });

  it("renders the bundle in a sandboxed iframe (no allow-same-origin)", async () => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ artifacts: [row] }), { status: 200 }),
    );
    renderWithQuery(<ArtifactPanel agentId="atlas" />);

    const frame = await screen.findByTestId("artifact-frame");
    expect(frame).toHaveAttribute("sandbox", "allow-scripts");
    expect(frame.getAttribute("sandbox")).not.toContain("allow-same-origin");
    expect(frame).toHaveAttribute("src", "/api/artifacts/art-1/html");
    expect(frame).toHaveAttribute("referrerpolicy", "no-referrer");
    expect(screen.getByTestId("artifact-url-stub")).toHaveTextContent(
      "/hosted/twin-lab--atlas",
    );
    expect(screen.getByTestId("artifact-local-badge")).toBeInTheDocument();
  });
});
