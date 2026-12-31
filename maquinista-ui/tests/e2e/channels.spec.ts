import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertInbox,
  pgUrlFromState,
  withDb,
} from "./support/db";

const dbRequired = () =>
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");

test.describe("web channels and agent DMs (ADR-0012 F-1/F-2)", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("mobile directory keeps the page inside a 360px viewport", async ({
    page,
  }) => {
    const longId = "viewer-12345678-1234-4234-8234-123456789abc-r5";
    await insertAgent({ id: longId, handle: null, status: "dead" });
    await withDb((c) =>
      c.query(
        `INSERT INTO channels (slug, name, kind)
         VALUES ('mobile-room', $1, 'channel')`,
        ["Mobile room with a deliberately long channel name to force truncation"],
      ),
    );

    await page.setViewportSize({ width: 360, height: 800 });
    await page.goto("/channels");
    await expect(page.getByTestId("chat-directory")).toBeVisible();
    await expect(
      page.getByTestId("directory-channel-mobile-room"),
    ).toBeVisible();
    await expect(
      page.getByTestId(`directory-agent-${longId}`),
    ).toBeVisible();

    const metrics = await page.evaluate(() => ({
      scrollWidth: document.documentElement.scrollWidth,
      clientWidth: document.documentElement.clientWidth,
      bodyScrollWidth: document.body.scrollWidth,
      innerWidth: window.innerWidth,
    }));
    expect(metrics.scrollWidth).toBeLessThanOrEqual(metrics.clientWidth);
    expect(metrics.bodyScrollWidth).toBeLessThanOrEqual(metrics.innerWidth);

    for (const testId of ["channels-directory", "agents-directory"]) {
      const box = await page.getByTestId(testId).boundingBox();
      expect(box).not.toBeNull();
      expect(box!.x).toBeGreaterThanOrEqual(0);
      expect(box!.x + box!.width).toBeLessThanOrEqual(360);
    }
  });

  test("create channel, message it, and see the agent reply with APP attribution", async ({
    page,
  }) => {
    await insertAgent({ id: "channel-agent", handle: "channel-agent" });

    await page.goto("/channels");
    await expect(page.getByTestId("chat-directory")).toContainText(
      "Agents and DMs",
    );
    await expect(
      page.getByTestId("directory-agent-channel-agent"),
    ).toBeVisible();

    await page.getByTestId("channel-create-trigger").click();
    await page.getByTestId("channel-name-input").fill("Launch Room");
    await page.getByTestId("channel-description-input").fill("launch chat");
    await page.getByTestId("channel-create-submit").click();

    await expect(page).toHaveURL(/\/channels\/launch-room$/);
    await expect(page.getByTestId("channel-title")).toContainText(
      "Launch Room",
    );

    await page.getByTestId("channel-composer-input").fill("hello channel");
    await page.getByTestId("channel-composer-send").click();
    await expect(page.getByTestId("conv-view")).toContainText(
      "hello channel",
    );

    const seeded = await withDb(async (c) => {
      const ch = await c.query(
        `SELECT id::text FROM channels WHERE slug = 'launch-room'`,
      );
      const inbox = await c.query(
        `SELECT id::text FROM agent_inbox
         WHERE agent_id = 'channel-agent' AND channel_id = $1
         ORDER BY enqueued_at DESC LIMIT 1`,
        [ch.rows[0].id],
      );
      return {
        channelId: ch.rows[0].id as string,
        inboxId: inbox.rows[0]?.id as string | undefined,
      };
    });
    expect(seeded.inboxId).toBeTruthy();

    // The agent's reply is an agent_outbox row carrying the channel stamp.
    await withDb((c) =>
      c.query(
        `INSERT INTO agent_outbox (agent_id, channel_id, in_reply_to, content)
         VALUES ('channel-agent', $1, $2, $3::jsonb)`,
        [
          seeded.channelId,
          seeded.inboxId,
          JSON.stringify({ text: "agent reply here" }),
        ],
      ),
    );

    await expect(page.getByTestId("conv-view")).toContainText(
      "agent reply here",
      { timeout: 10_000 },
    );
    const attribution = page.getByTestId("app-attribution").last();
    await expect(attribution).toContainText("channel-agent");
    await expect(attribution).toContainText("APP");
  });

  test("one post renders once for a two-agent channel; A2A keeps sender attribution", async ({
    page,
  }) => {
    await insertAgent({ id: "alice", handle: "alice" });
    await insertAgent({ id: "bob", handle: "bob" });

    await page.goto("/channels");
    await page.getByTestId("channel-create-trigger").click();
    await page.getByTestId("channel-name-input").fill("Two Agents");
    // Channel creation selects every agent by default; pin the expectation
    // so this test really covers a 2+ member fan-out.
    await expect(page.getByTestId("channel-agent-alice")).toBeChecked();
    await expect(page.getByTestId("channel-agent-bob")).toBeChecked();
    await page.getByTestId("channel-create-submit").click();
    await expect(page).toHaveURL(/\/channels\/two-agents$/);

    await page.getByTestId("channel-composer-input").fill("single broadcast");
    await page.getByTestId("channel-composer-send").click();
    await expect(page.getByTestId("conv-view")).toContainText(
      "single broadcast",
    );
    // One logical operator message, not one bubble per member agent.
    await expect(page.getByTestId("conv-user-message")).toHaveCount(1);

    const channelID = await withDb(async (c) => {
      const r = await c.query(
        `SELECT id::text FROM channels WHERE slug = 'two-agents'`,
      );
      const inbox = await c.query(
        `SELECT COUNT(*)::int AS n FROM agent_inbox
         WHERE channel_id = $1 AND content->>'text' = 'single broadcast'`,
        [r.rows[0].id],
      );
      if (inbox.rows[0].n !== 2) {
        throw new Error(`fan-out rows = ${inbox.rows[0].n}; want 2`);
      }
      return r.rows[0].id as string;
    });

    // An A2A row stamped into the channel is from alice, not the operator.
    await withDb((c) =>
      c.query(
        `INSERT INTO agent_inbox
           (agent_id, from_kind, from_id, origin_channel, external_msg_id,
            content, status, channel_id)
         VALUES ('bob', 'agent', 'alice', 'a2a', 'a2a-note:bob',
                 $1::jsonb, 'pending', $2)`,
        [JSON.stringify({ text: "a2a note" }), channelID],
      ),
    );
    await expect(page.getByTestId("conv-agent-message")).toContainText(
      "a2a note",
      { timeout: 10_000 },
    );
    const inbound = page.getByTestId("inbox-attribution").last();
    await expect(inbound).toContainText("alice");
    await expect(inbound).toContainText("AGENT");
    await expect(page.getByTestId("conv-user-message")).toHaveCount(1);
  });

  test("join a channel, add an agent member, and message from the web app", async ({
    page,
  }) => {
    await insertAgent({ id: "joiner", handle: "joiner" });
    await withDb((c) =>
      c.query(
        `INSERT INTO channels (slug, name, kind)
         VALUES ('open-room', 'Open Room', 'channel')`,
      ),
    );

    await page.goto("/channels/open-room");
    await expect(page.getByTestId("channel-title")).toContainText("Open Room");
    await page.getByTestId("channel-join").click();
    await expect(page.getByTestId("channel-joined-badge")).toBeVisible();
    await expect
      .poll(async () =>
        withDb(async (c) => {
          const r = await c.query(
            `SELECT COUNT(*)::int AS n FROM channel_members
             WHERE member_kind = 'user' AND member_id = 'operator'`,
          );
          return r.rows[0].n as number;
        }),
      )
      .toBe(1);

    await page.getByTestId("channel-add-member-select").selectOption("joiner");
    await page.getByTestId("channel-add-member").click();
    await expect(page.getByTestId("channel-members")).toContainText("joiner");

    await page.getByTestId("channel-composer-input").fill("welcome joiner");
    await page.getByTestId("channel-composer-send").click();
    await expect(page.getByTestId("conv-view")).toContainText("welcome joiner");
    await expect
      .poll(async () =>
        withDb(async (c) => {
          const r = await c.query(
            `SELECT COUNT(*)::int AS n
             FROM agent_inbox i JOIN channels ch ON ch.id = i.channel_id
             WHERE ch.slug = 'open-room' AND i.agent_id = 'joiner'
               AND i.content->>'text' = 'welcome joiner'`,
          );
          return r.rows[0].n as number;
        }),
      )
      .toBe(1);
  });

  test("DM view reads and writes the same inbox/outbox rows", async ({
    page,
  }) => {
    await insertAgent({ id: "dm-agent", handle: "dm-agent" });
    await insertInbox("dm-agent", "dm history");

    await page.goto("/dms/dm-agent");
    await expect(page.getByTestId("dm-title")).toContainText("dm-agent");
    await expect(page.getByTestId("conv-view")).toContainText("dm history");

    await page.getByTestId("composer-input").fill("dm new message");
    await page.getByTestId("composer-send").click();
    await expect(page.getByTestId("conv-view")).toContainText(
      "dm new message",
    );

    const row = await withDb(async (c) => {
      const r = await c.query(
        `SELECT origin_channel, channel_id
         FROM agent_inbox
         WHERE agent_id = 'dm-agent'
           AND content->>'text' = 'dm new message'
         ORDER BY enqueued_at DESC LIMIT 1`,
      );
      const channels = await c.query(`SELECT COUNT(*)::int AS n FROM channels`);
      return { row: r.rows[0], channels: channels.rows[0].n as number };
    });
    expect(row.row.origin_channel).toBe("dashboard");
    expect(row.row.channel_id).toBeNull();
    expect(row.channels).toBe(0);
  });
});
