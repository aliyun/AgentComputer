# Console Configuration Walkthrough

These examples use the console. Example values are not a factory snapshot: check the saved target, running values and system support on your instance.

## Example 1: Change Computer memory

To change the memory limit to `4g`:

1. Log in to the [admin console](/guide/console) and open **Execution Environment → Docker mode**. Check the running mode, Computer state, saved memory target and running memory value.
2. Enter `4g` in the memory limit field. Leave the template, CPU, host ports, mounts and MCP definitions unchanged.
3. If Docker mode is running, choose **Preview and apply Computer configuration**, review the differences, then choose **Prepare image**. This pulls the official `:latest` even though only memory changed. Once the image is ready, explicitly confirm creation or replacement as described in [Apply Computer configuration](/guide/config/execution#apply-computer-configuration). Back up important files before replacing the Computer. Choose **Save only** if you are not ready to apply.
4. Wait for completion and verify the effective memory limit and Computer health. If the operation fails, times out, or is interrupted, check the actual resource state before retrying.

Outside Docker mode, use **Save configuration**. This does not start a Computer. The saved memory limit is included in the preview when you explicitly switch into Docker mode.

## Example 2: Switch from Docker mode to a host mode

1. Check system support in **Execution Environment**. Unsupported or unverified modes are disabled with a reason.
2. First disable and apply each blocking MCP service listed in the preview, separately on **MCP Servers**. The default Playwright service depends on the Computer and must be handled before leaving Docker mode. Saving a disabled target is insufficient; combining disable and mode switch cannot bypass this dependency.
3. Wait until disabling finishes, old calls end and the connection is released. Return to Execution Environment, choose **Switch running mode**, review target settings, mode differences and risks, then confirm.
4. Wait for the result and verify the actual running mode. Switching does not delete a retained Computer. Switching back to Docker mode does not automatically enable disabled MCP services; explicitly enable and apply them when needed.

`local` executes directly on the host without command isolation. `local-restricted` requires verified Linux isolation dependencies. Runtime failure never automatically weakens isolation. A fresh installation selects the strongest supported mode and disables Playwright by default if that initial mode is not Docker mode; existing settings are not automatically changed.

## Example 3: Limit file access

1. Open **Settings → Filesystem** and retain only the host directories you need in the allowed-directory list, for example `/home/agentcomputer/workspace`.
2. In Docker mode, also check **Execution Environment → Docker mode → Volume mounts** so directories needed by commands are mounted into the Computer. The file API uses host paths; commands use container paths.
3. Choose **Save and apply** and review the directory-policy changes. After success, new file requests use the new policy; existing work retains its prior policy. An explicitly empty allowed-directory list makes file access unavailable.

To reduce agent-visible tools instead, turn off individual tools on **MCP Tools**; this does not disable REST execution access. See [file access policy](/guide/config/integrations#filesystem) for the full constraints.

## Example 4: Change the listener port

1. In **Settings**, edit the HTTP listener port and review the running listener, saved target and trusted Admin Origin. For a proxy deployment, prepare a reachable new admin address first.
2. Preview and apply the target, explicitly confirming the restart-required impact. The old listener remains active: **Pending restart** is not a completed port switch.
3. In a maintenance window, restart through the console operation supported by your instance or its process manager. Restarting after a save-only change will not activate that target.
4. Log in at the new admin address with the unchanged token and verify the new process, running listener and service health. Do not use `0.0.0.0` as a browser address.

Database, master-key and token locations are not everyday form edits. Initialization and backup follow the [offline maintenance guide](/guide/config/basics#storage-and-secrets).
