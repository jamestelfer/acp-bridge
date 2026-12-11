# Configure provider credentials

This guide configures LLM provider credentials so Crush can run models for sessions opened through `acp-bridge`.

## Prerequisites

- Crush `v0.105.0` or later configured with at least one model provider.
- Credentials for your chosen provider (an API key, Google Application Default Credentials, an AWS profile, or a `crush login` sign-in).

## Credential location

Crush resolves environment-variable credentials (such as `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, or `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`) when a client first opens a project directory. `acp-bridge` forwards its own environment only to local servers: a Unix socket, a named pipe, or a loopback HTTP URL (`localhost`, `127.0.0.1`, `::1`). Remote servers never receive the bridge's environment ([ADR 2](../adr/0002-environment-only-to-local-servers.md)).

| Server mode | Where to set provider environment variables | How to apply changes |
| --- | --- | --- |
| `--shared` | The bridge's `env` in your editor config, and any Crush TUI sharing the server | Stop all clients of the shared server and wait 70 seconds for it to close the workspace and exit |
| `--managed` | The bridge's `env` in your editor config | Restart the bridge (reopen the agent in your editor) |
| External server (local) | Either the bridge's `env` or the shell that starts `crush server` | Restart `crush server` |
| External server (remote) | The environment of the process running `crush server` on the remote host | Restart `crush server` on the remote host |

The first client to open a project directory sets that directory's environment on the server. Later clients opening the same directory with different variables do not replace it until the server restarts.

## Editor environment variables

1. Add the variables your provider reads to the `env` block of your editor's `acp-bridge` entry:

   ```json
   {
     "command": "acp-bridge",
     "args": ["--shared"],
     "env": {
       "ANTHROPIC_API_KEY": "<api-key>"
     }
   }
   ```

   For Vertex AI, set `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`:

   ```json
   {
     "command": "acp-bridge",
     "args": ["--shared"],
     "env": {
       "VERTEXAI_PROJECT": "my-project",
       "VERTEXAI_LOCATION": "global"
     }
   }
   ```

2. Apply the updated environment according to your server mode (see [Credential location](#credential-location)):
   - **`--shared`:** Stop every client using the shared server (all editor agents and Crush TUIs), wait 70 seconds for it to close the workspace and exit, and reopen the agent in your editor.
   - **`--managed`:** Restart the agent in your editor so the bridge starts a new child server.
   - **External server:** Restart `crush server`, and reload the agent in your editor if you changed its `env`.
3. Open a new session and check the model selector in your editor. Models from every enabled provider appear when credentials resolve successfully.

## Local host authentication

Credentials stored on disk live on the machine running `crush server` and do not need to be copied into editor `env` blocks:

- **Crush sign-in:** Run `crush login` in a terminal on the server host.
- **Google Vertex AI (ADC):** Run `gcloud auth application-default login` on the server host and pass `VERTEXAI_PROJECT` and `VERTEXAI_LOCATION`.
- **AWS Bedrock:** Sign in to your AWS profile on the server host and pass `AWS_PROFILE` (and `AWS_REGION` if required).
- **Crush configuration:** Set an `api_key` in your global Crush config (`crush.json`).

## Troubleshoot missing credentials

- **No usable provider:** Crush builds no agent for the directory. At `session/new`, `acp-bridge` logs a warning to the diagnostic file. When you send a prompt, the editor receives an error naming the current model's provider and the exact environment variables it expects.
- **One provider dropped while another works:** Crush silently replaces the selected model with the remaining provider's default model and saves that replacement as your preferred model. Check the active model shown in your editor after changing credentials.
- **Invalid or expired key:** The turn fails with Crush's provider error message. Refresh the credential, restart the server (or let the shared server idle out), and retry.
