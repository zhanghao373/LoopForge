# Personal LOOP routing

An optional, instance-wide policy reserves one personal machine for an explicit set of evaluation workflows. Configure all three environment variables on the platform and any separate workers.

| Variable | Value |
| --- | --- |
| `AGENTFLOW_PRIMARY_RUNNER` | Registered ID of the primary machine |
| `AGENTFLOW_EVAL_RUNNER` | Distinct registered ID of the evaluation machine |
| `AGENTFLOW_EVAL_WORKFLOWS` | Comma-separated exact workflow IDs, no wildcards |

Use this mode for one responsible account with two personal runners. Both machines must belong to that account. Set the primary machine as the default for conversations. Set each runner's run limit in the execution machines page. When using an SSH tunnel, forward a loopback port on each machine and bind the runner to the forwarded URL.

The launcher shows only the matching machine. Runs, script tasks and nested LOOPs must agree on the same machine. A conflict, unavailable machine or unbound ID blocks execution. Retry after restoring the same machine. Standalone runner tasks must explicitly target the primary machine. The evaluation machine cannot accept standalone chat processes or interactive terminals. This routing policy does not sandbox the content of an approved evaluation workflow. Restrict template editing to trusted users.

Drain active work before changing the IDs. A rebind can invalidate queued tasks. Remove all three settings and restart the platform to restore standard routing. No database migration is required.
