<!-- BEGIN:nextjs-agent-rules -->
# This is NOT the Next.js you know

This version has breaking changes — APIs, conventions, and file structure may all differ from your training data. Read the relevant guide in `node_modules/next/dist/docs/` before writing any code. Heed deprecation notices.
<!-- END:nextjs-agent-rules -->

## UI changes must pass the WIG checklist

Any change to the rendered dashboard must run the house Web Interface Guidelines pass in [`../docs/design/wig-checklist.md`](../docs/design/wig-checklist.md) before completion. Put the result in the task completion summary / PR `## What?` (`WIG: pass` with 390 px + contrast checks, or `WIG: exceptions — <item>: <reason>`). The reviewer treats a missing or incomplete pass as `request_changes` (see `../MAQUINISTA.md`).
