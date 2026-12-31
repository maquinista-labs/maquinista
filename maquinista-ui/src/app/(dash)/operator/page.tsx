// The Operator queue now lives inside the unified Inbox as the Actions
// filter. Keep /operator resolving so Telegram /dashboard habits, old
// bookmarks, and Fleet Pulse deep-links land on the Actions view instead of
// a 404.

import { redirect } from "next/navigation";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default function OperatorPage() {
  redirect("/inbox?filter=actions");
}
