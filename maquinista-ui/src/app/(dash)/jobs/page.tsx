// Jobs page — scheduled_jobs + webhook_handlers, read through the router.

import { JobsPageClient } from "@/components/dash/jobs-page-client";
import { serverGetJSON } from "@/lib/server-api";
import type { JobsList } from "@/lib/types";

export const dynamic = "force-dynamic";
export const revalidate = 0;

export default async function JobsPage() {
  let jobs: JobsList = { scheduled: [], webhooks: [] };
  let error: string | null = null;
  try {
    jobs = await serverGetJSON<JobsList>("/api/jobs");
  } catch (err) {
    error = err instanceof Error ? err.message : String(err);
  }

  return (
    <section className="mx-auto w-full max-w-screen-md px-4 py-4 sm:py-6 lg:max-w-4xl">
      <h2 className="mb-3 text-title font-semibold sm:text-display">Jobs</h2>

      {error && (
        <p
          data-testid="jobs-error"
          className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
        >
          {error}
        </p>
      )}

      {!error && <JobsPageClient initial={jobs} />}
    </section>
  );
}
