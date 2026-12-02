opencode v2.4.3 runs, driven by ../prior_art_client.py.
Configuration: release binary opencode-linux-arm64 (`opencode acp`), isolated XDG_CONFIG_HOME/XDG_DATA_HOME/
XDG_STATE_HOME/XDG_CACHE_HOME, GOOGLE_APPLICATION_CREDENTIALS=<gcloud application-default credentials>;
opencode.json: {"model":"google-vertex/gemini-3.1-pro-preview",
  "provider":{"google-vertex":{"options":{"project":"<project>","location":"global"}}}}
forward.*   (first pass) default permissions.
vertex-*    (2026-12-02) the same plus "permission":{"edit":"ask"}, so the child's file write asks.
  Prompt: start one general subagent with the task tool: `sleep 15` with bash, then create notes.txt; end the turn at once.
  vertex-child-approval        linger 90 s
  vertex-cancel-after-answer   session/cancel 3 s after the answer
  vertex-second-after-answer   second prompt 3 s after the answer
clientCapabilities: {"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}; no `subagents` run:
opencode reads only its own `_meta` "opencode/child-session-updates" (crates/acp/src/capabilities.rs L3-16).
