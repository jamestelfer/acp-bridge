# Changelog

## [0.9.0](https://github.com/jamestelfer/acp-bridge/compare/v0.8.1...v0.9.0) (2026-12-23)


### Features

* show each model's provider in T3 Code's model picker ([#304](https://github.com/jamestelfer/acp-bridge/issues/304)) ([9745029](https://github.com/jamestelfer/acp-bridge/commit/9745029dee4052646b5c5d2d8c37cacac8034baa))

## [0.8.1](https://github.com/jamestelfer/acp-bridge/compare/v0.8.0...v0.8.1) (2026-12-19)


### Bug Fixes

* **deps:** update node.js to v26.15.1 ([#290](https://github.com/jamestelfer/acp-bridge/issues/290)) ([dc15690](https://github.com/jamestelfer/acp-bridge/commit/dc156908ccf6bd345b539f0eb135c129f356bb97))


### Code Refactoring

* drive bridge turns through a pure state machine ([#291](https://github.com/jamestelfer/acp-bridge/issues/291)) ([8e840c6](https://github.com/jamestelfer/acp-bridge/commit/8e840c67cd49e384ffadb1fefbcebbbf90280394))

## [0.8.0](https://github.com/jamestelfer/acp-bridge/compare/v0.7.0...v0.8.0) (2026-12-17)


### Features

* accept PDF attachments in prompts ([#267](https://github.com/jamestelfer/acp-bridge/issues/267)) ([6b4319c](https://github.com/jamestelfer/acp-bridge/commit/6b4319cab7fb5574225b129f91eb19ab4366955b))
* delete sessions from the editor ([#279](https://github.com/jamestelfer/acp-bridge/issues/279)) ([34835b9](https://github.com/jamestelfer/acp-bridge/commit/34835b9ceb1fcab4278b00f28af2d6ec73cd74a8))
* name background shells in their tool calls and stream command output ([#268](https://github.com/jamestelfer/acp-bridge/issues/268)) ([ccf30f0](https://github.com/jamestelfer/acp-bridge/commit/ccf30f07565d2aa98115a4c562e5b7db9164e526))
* paginate session/list and list server-open workspaces ([#281](https://github.com/jamestelfer/acp-bridge/issues/281)) ([5a64cbb](https://github.com/jamestelfer/acp-bridge/commit/5a64cbbaae072f0a9d593622422f336cdd2e9e89))
* read the current mode from Crush so the editor shows changes made elsewhere ([#256](https://github.com/jamestelfer/acp-bridge/issues/256)) ([cab4bf6](https://github.com/jamestelfer/acp-bridge/commit/cab4bf6d41ed50ff7828871d8b6c3e2370ce19cd))
* steer a running turn with _session/steering ([#271](https://github.com/jamestelfer/acp-bridge/issues/271)) ([a09553f](https://github.com/jamestelfer/acp-bridge/commit/a09553f7ef6d28a989dac76be8e886ec094022cc))
* support audio prompts and audio attachments ([#283](https://github.com/jamestelfer/acp-bridge/issues/283)) ([2ade434](https://github.com/jamestelfer/acp-bridge/commit/2ade434a79a9c286735922e5076ef004b5af8511))


### Bug Fixes

* **deps:** update dependency crush to v1 ([#286](https://github.com/jamestelfer/acp-bridge/issues/286)) ([c702ecc](https://github.com/jamestelfer/acp-bridge/commit/c702eccfbfd61d2f966883efda31fa85f413ae61))
* **deps:** update dependency goreleaser to v2.20.5 ([#243](https://github.com/jamestelfer/acp-bridge/issues/243)) ([9a52e71](https://github.com/jamestelfer/acp-bridge/commit/9a52e7156997735fd34b5c2c35d17070a579785c))
* **deps:** update go dependencies ([#288](https://github.com/jamestelfer/acp-bridge/issues/288)) ([895062b](https://github.com/jamestelfer/acp-bridge/commit/895062b1a19324c758e5d97c319a863dca38e634))
* **deps:** update jdx/mise-action action to v5.6.0 ([#272](https://github.com/jamestelfer/acp-bridge/issues/272)) ([23698f9](https://github.com/jamestelfer/acp-bridge/commit/23698f938626a612a7b4d9c2747a05ba247f4ad6))
* **deps:** update jdx/mise-action action to v5.6.2 ([#289](https://github.com/jamestelfer/acp-bridge/issues/289)) ([2624449](https://github.com/jamestelfer/acp-bridge/commit/2624449771928ca82ee4215fdc2a96004357bc01))
* **deps:** update mise packages ([#282](https://github.com/jamestelfer/acp-bridge/issues/282)) ([08508ee](https://github.com/jamestelfer/acp-bridge/commit/08508ee3c75d850a6c65aae2ce0db56c876227e8))
* **deps:** update module github.com/tidwall/gjson to v1.21.3 ([#249](https://github.com/jamestelfer/acp-bridge/issues/249)) ([8c35cfb](https://github.com/jamestelfer/acp-bridge/commit/8c35cfbf68eff944eb7bc456df964aa38812f4e9))
* **deps:** update module github.com/urfave/cli/v3 to v3.15.0 ([#287](https://github.com/jamestelfer/acp-bridge/issues/287)) ([ef127bc](https://github.com/jamestelfer/acp-bridge/commit/ef127bca37056949989f7a79bb1f5e2769c1d3f9))
* **deps:** update node.js to v26.15.0 ([#252](https://github.com/jamestelfer/acp-bridge/issues/252)) ([fc7897e](https://github.com/jamestelfer/acp-bridge/commit/fc7897e9c9c2c8e3b4c011a44b4bcd572efc635c))
* end a prompt with its error when its turn fails during a session load ([#277](https://github.com/jamestelfer/acp-bridge/issues/277)) ([3010b2a](https://github.com/jamestelfer/acp-bridge/commit/3010b2aeafa7e87ab0e7fa51d5d4bd34f2dc8f66))
* exit when the editor stops reading during shutdown ([#276](https://github.com/jamestelfer/acp-bridge/issues/276)) ([560d813](https://github.com/jamestelfer/acp-bridge/commit/560d813995da46bf23caa680031a01bee4d07278))
* explain lost-run checks in diagnostics and record ADR 25 ([#278](https://github.com/jamestelfer/acp-bridge/issues/278)) ([1bee15b](https://github.com/jamestelfer/acp-bridge/commit/1bee15b65d3fb68428fb74f1b2556a6195d06911))
* fail a prompt whose run ended unseen while the event stream was down ([#263](https://github.com/jamestelfer/acp-bridge/issues/263)) ([8ac439e](https://github.com/jamestelfer/acp-bridge/commit/8ac439e67513f1bc5ed942bbce87c30e4d15351c))
* hide Crush 1.0.0's compaction footer from editors ([#250](https://github.com/jamestelfer/acp-bridge/issues/250)) ([acd245d](https://github.com/jamestelfer/acp-bridge/commit/acd245dcd2138eb3b0149aad988465427aaf622a))
* let a --shared Crush server exit once its clients leave ([#241](https://github.com/jamestelfer/acp-bridge/issues/241)) ([45d2559](https://github.com/jamestelfer/acp-bridge/commit/45d255991b1479e4d93ab874e55fafca5e27b659))
* let managed Crush servers self-exit and ignore SIGPIPE ([#280](https://github.com/jamestelfer/acp-bridge/issues/280)) ([347154b](https://github.com/jamestelfer/acp-bridge/commit/347154b0cad68877d7dbf0c9f09bb174cfec4978))
* re-apply session model pins after a Crush server restart ([#242](https://github.com/jamestelfer/acp-bridge/issues/242)) ([8beaef8](https://github.com/jamestelfer/acp-bridge/commit/8beaef877656031a03d1aad837795f609188ae6e))
* serialise mode changes per directory so the bridge records the mode Crush applied last ([#255](https://github.com/jamestelfer/acp-bridge/issues/255)) ([3f4321e](https://github.com/jamestelfer/acp-bridge/commit/3f4321e741cdca7372b6ef711c32ccb561f9c8fa))
* show a loaded session as new as the event stream has it ([#275](https://github.com/jamestelfer/acp-bridge/issues/275)) ([4c3cbf5](https://github.com/jamestelfer/acp-bridge/commit/4c3cbf53973c8d90be772472d701216767016867))
* show a new session's current model when the mode changes straight after it opens ([#259](https://github.com/jamestelfer/acp-bridge/issues/259)) ([cf6fc43](https://github.com/jamestelfer/acp-bridge/commit/cf6fc43e7abdaedafdba95982ff72776c947dada))
* show every session the mode Crush is in after overlapping changes ([#273](https://github.com/jamestelfer/acp-bridge/issues/273)) ([bea2535](https://github.com/jamestelfer/acp-bridge/commit/bea2535d0e6bf41c3188c2d788f3bf3a58933df9))
* show the model Crush will use when it changes while a session is answered ([#264](https://github.com/jamestelfer/acp-bridge/issues/264)) ([2a4c3cf](https://github.com/jamestelfer/acp-bridge/commit/2a4c3cf017def426f4ea0bbb0fb6dc34924b5275))
* start the managed server when another process takes its port ([#266](https://github.com/jamestelfer/acp-bridge/issues/266)) ([d4f6a3a](https://github.com/jamestelfer/acp-bridge/commit/d4f6a3a2a725b93c776cc9b8b68ceb21c005e774))
* stop showing subagent reports after their prompt has been answered ([#260](https://github.com/jamestelfer/acp-bridge/issues/260)) ([87e0d0d](https://github.com/jamestelfer/acp-bridge/commit/87e0d0df5aae78be65df1f0c20ebabe0a31b1217))

## [0.7.0](https://github.com/jamestelfer/acp-bridge/compare/v0.6.0...v0.7.0) (2026-12-10)


### Features

* expose reasoning and mode as session config options ([#233](https://github.com/jamestelfer/acp-bridge/issues/233)) ([acce612](https://github.com/jamestelfer/acp-bridge/commit/acce612ec724060c88a218368bddad8b60d22514))


### Bug Fixes

* cancel a prompt whose session/cancel runs before it registers ([#238](https://github.com/jamestelfer/acp-bridge/issues/238)) ([523b924](https://github.com/jamestelfer/acp-bridge/commit/523b924c6cd5d0e822ecaef8d9dd9b5efbd0eee7))
* **deps:** update dependency go to v1.27.5 ([#231](https://github.com/jamestelfer/acp-bridge/issues/231)) ([e26f0e1](https://github.com/jamestelfer/acp-bridge/commit/e26f0e1c61db53e1e66c907d6bc81ddc04ebde06))
* **deps:** update dependency goreleaser to v2.20.4 ([#234](https://github.com/jamestelfer/acp-bridge/issues/234)) ([f1f623f](https://github.com/jamestelfer/acp-bridge/commit/f1f623fe812280ff33acbe3edd71bec3a9ae24de))
* **deps:** update go dependencies ([#232](https://github.com/jamestelfer/acp-bridge/issues/232)) ([7a43082](https://github.com/jamestelfer/acp-bridge/commit/7a4308245b88956a8f9a26b08b68622be3643a5f))

## [0.6.0](https://github.com/jamestelfer/acp-bridge/compare/v0.5.0...v0.6.0) (2026-12-07)


### Features

* show Crush compaction and offer Crush commands as slash commands ([#229](https://github.com/jamestelfer/acp-bridge/issues/229)) ([9ac9f20](https://github.com/jamestelfer/acp-bridge/commit/9ac9f204325a1ebf08e3e520f9e272b0dd9f545b))

## [0.5.0](https://github.com/jamestelfer/acp-bridge/compare/v0.4.0...v0.5.0) (2026-12-06)


### Features

* **crushevent:** add single-pass event parser ([#193](https://github.com/jamestelfer/acp-bridge/issues/193)) ([ebde154](https://github.com/jamestelfer/acp-bridge/commit/ebde154265c9a03d7ceecdff6c63d50bdfdb5835))


### Bug Fixes

* **bridge:** bound the catch-up after a reconnect ([#222](https://github.com/jamestelfer/acp-bridge/issues/222)) ([459a9d4](https://github.com/jamestelfer/acp-bridge/commit/459a9d49f228680d3f4fd8e705181b73f9b12a95))
* **bridge:** cancel prompted Crush runs when the editor disconnects ([#220](https://github.com/jamestelfer/acp-bridge/issues/220)) ([505221b](https://github.com/jamestelfer/acp-bridge/commit/505221bdaf840ace2ce001b6b0722ce5ac45508c))
* **bridge:** catch up usage after a lost event stream ([#198](https://github.com/jamestelfer/acp-bridge/issues/198)) ([da214b4](https://github.com/jamestelfer/acp-bridge/commit/da214b424ab03f78d5b0949a2eb48d1b8954bb81))
* **bridge:** explain a prompt Crush refuses as busy ([#205](https://github.com/jamestelfer/acp-bridge/issues/205)) ([6782e00](https://github.com/jamestelfer/acp-bridge/commit/6782e00c177069370c0c82e38d3e26b66905a4ae))
* **bridge:** replay renders history without changing turn state ([#225](https://github.com/jamestelfer/acp-bridge/issues/225)) ([09ea4c4](https://github.com/jamestelfer/acp-bridge/commit/09ea4c44e45a1d09145fc7cf29f92c09af65370b))
* **bridge:** stop reconnecting when Crush comes back as an unsupported version ([#221](https://github.com/jamestelfer/acp-bridge/issues/221)) ([f002695](https://github.com/jamestelfer/acp-bridge/commit/f0026953a760a57c1d119632d22805321c3c3522))
* **bridge:** time-box permission grants so a re-delivered request is asked again ([#217](https://github.com/jamestelfer/acp-bridge/issues/217)) ([3ab6c24](https://github.com/jamestelfer/acp-bridge/commit/3ab6c242b110bffe659234b0d199756362548716))
* **bridge:** withdraw permission requests on session/cancel ([#219](https://github.com/jamestelfer/acp-bridge/issues/219)) ([9ee7bf3](https://github.com/jamestelfer/acp-bridge/commit/9ee7bf3a7adaca66441c58ffbb62e79280daacac))
* **crush:** end a silent event stream when the server stops answering ([#203](https://github.com/jamestelfer/acp-bridge/issues/203)) ([9e5bff5](https://github.com/jamestelfer/acp-bridge/commit/9e5bff598d8d215c8a7ab625bedcbe5a52f41ce5))
* **crush:** give every Crush call a default deadline ([#202](https://github.com/jamestelfer/acp-bridge/issues/202)) ([aeb223a](https://github.com/jamestelfer/acp-bridge/commit/aeb223a5eabb296b9b0419b231f611113e7237b7))
* **crushserver:** restart a crashed managed Crush at the same URL ([#204](https://github.com/jamestelfer/acp-bridge/issues/204)) ([117a898](https://github.com/jamestelfer/acp-bridge/commit/117a898f3b16a18c0f5fb1c1ddcd4ce6d10ab278))
* **translate,bridge:** withdraw a permission request Crush resolved elsewhere ([#218](https://github.com/jamestelfer/acp-bridge/issues/218)) ([c553254](https://github.com/jamestelfer/acp-bridge/commit/c5532546f12bd78ca23a5843ef30d97ac9bc4449))


### Performance Improvements

* **bridge:** decode tool inputs once and pre-validate wire logs ([#195](https://github.com/jamestelfer/acp-bridge/issues/195)) ([fc73f90](https://github.com/jamestelfer/acp-bridge/commit/fc73f90270fcc0cc3304bdf60197653ebb2e5da5))
* **bridge:** move editor writes to a per-directory ordered sender ([#226](https://github.com/jamestelfer/acp-bridge/issues/226)) ([3927873](https://github.com/jamestelfer/acp-bridge/commit/3927873634e6ebe536b060db47c4e965541a44d1))
* **bridge:** move unknown-parent lookup off trMu ([#215](https://github.com/jamestelfer/acp-bridge/issues/215)) ([8da8448](https://github.com/jamestelfer/acp-bridge/commit/8da84485bdd1fada21fb99d0a9a8a92cb5a0438f))

## [0.4.0](https://github.com/jamestelfer/acp-bridge/compare/v0.3.0...v0.4.0) (2026-12-05)


### Features

* emit ACP session_info_update when Crush retitles a session ([#171](https://github.com/jamestelfer/acp-bridge/issues/171)) ([4884b9a](https://github.com/jamestelfer/acp-bridge/commit/4884b9af62ce366baed078cc764f58a52ff83e67))
* report context usage and session cost to the editor ([#169](https://github.com/jamestelfer/acp-bridge/issues/169)) ([3452adc](https://github.com/jamestelfer/acp-bridge/commit/3452adc24e4653859a941c8809407c769394f985))
* send Crush session todos to the editor as ACP plan updates ([#170](https://github.com/jamestelfer/acp-bridge/issues/170)) ([4a81548](https://github.com/jamestelfer/acp-bridge/commit/4a81548ab9c283004e7749f3e24dfecc7f931f99))


### Bug Fixes

* switch the model of each session on Crush v0.105.0 ([#173](https://github.com/jamestelfer/acp-bridge/issues/173)) ([57cc99d](https://github.com/jamestelfer/acp-bridge/commit/57cc99d3d5189440b06f0345db35c2dacc3af9e7))

## [0.3.0](https://github.com/jamestelfer/acp-bridge/compare/v0.2.0...v0.3.0) (2026-12-04)


### Features

* standardize env overrides for all flags and improve CLI help ([#140](https://github.com/jamestelfer/acp-bridge/issues/140)) ([370edc0](https://github.com/jamestelfer/acp-bridge/commit/370edc0367ebf5dfd28860b2ba4a722a8978603f))


### Bug Fixes

* keep the shared crush server alive when a bridge's process tree is killed ([#141](https://github.com/jamestelfer/acp-bridge/issues/141)) ([62b06f1](https://github.com/jamestelfer/acp-bridge/commit/62b06f1cf586eed8ea5bfd96cc77214d1696dc5b))

## [0.2.0](https://github.com/jamestelfer/acp-bridge/compare/v0.1.1...v0.2.0) (2026-12-02)


### Features

* hold a prompt until the subagent work it started has finished ([#62](https://github.com/jamestelfer/acp-bridge/issues/62)) ([#130](https://github.com/jamestelfer/acp-bridge/issues/130)) ([695e659](https://github.com/jamestelfer/acp-bridge/commit/695e6599c3cd942b735ccd73144cf8a380fee9b3))
* show a subagent's tool calls and report in the root session ([#64](https://github.com/jamestelfer/acp-bridge/issues/64)) ([#131](https://github.com/jamestelfer/acp-bridge/issues/131)) ([214b560](https://github.com/jamestelfer/acp-bridge/commit/214b560d4821eb481582fdff03944c4af193f609))


### Bug Fixes

* ask a subagent's permission requests through the root session ([#63](https://github.com/jamestelfer/acp-bridge/issues/63)) ([#129](https://github.com/jamestelfer/acp-bridge/issues/129)) ([f64ac29](https://github.com/jamestelfer/acp-bridge/commit/f64ac29ebe9c8718f1153ae0a729d1b16aaf56c6))
* ask Crush for an interactive agent after opening a workspace ([#121](https://github.com/jamestelfer/acp-bridge/issues/121)) ([aa29c59](https://github.com/jamestelfer/acp-bridge/commit/aa29c597e6d30a71ab47aa39aeea8561e5f952a9))
* **deps:** update dependency crush to v0.104.0 ([#137](https://github.com/jamestelfer/acp-bridge/issues/137)) ([d7e14e5](https://github.com/jamestelfer/acp-bridge/commit/d7e14e51ded96e04560f4e1a888b6f898b3b43de))
* **deps:** update jdx/mise-action action to v5.5.0 ([#138](https://github.com/jamestelfer/acp-bridge/issues/138)) ([b09171f](https://github.com/jamestelfer/acp-bridge/commit/b09171fc60e3b6bf7d3029d66e3ecdeb49d391da))
* **deps:** update module github.com/maruel/natural to v1.3.1 ([#136](https://github.com/jamestelfer/acp-bridge/issues/136)) ([147ea82](https://github.com/jamestelfer/acp-bridge/commit/147ea825c28af608b1efc57f7277073970c991a2))
* **deps:** update node.js to v26.14.0 ([#139](https://github.com/jamestelfer/acp-bridge/issues/139)) ([4434259](https://github.com/jamestelfer/acp-bridge/commit/44342597b07432a691ca775992ba3358ffb30d18))
* end each prompt on its own run's run_complete, matched by run_id ([#122](https://github.com/jamestelfer/acp-bridge/issues/122)) ([d0da8ad](https://github.com/jamestelfer/acp-bridge/commit/d0da8adb63b38c93e2ee5cc71ced25247d0ab653))

## [0.1.1](https://github.com/jamestelfer/crush-acp-bridge/compare/v0.1.0...v0.1.1) (2026-12-01)


### Bug Fixes

* answer requests already read when the editor closes stdin ([#115](https://github.com/jamestelfer/crush-acp-bridge/issues/115)) ([ef79e58](https://github.com/jamestelfer/crush-acp-bridge/commit/ef79e58d2a6193430f895d33ab131c3446250d39))
* make prompt records follow the diagnostic record rules ([#114](https://github.com/jamestelfer/crush-acp-bridge/issues/114)) ([890a150](https://github.com/jamestelfer/crush-acp-bridge/commit/890a150599ff262ff0801ce05141ec0e89512496))

## 0.1.0 (2026-12-01)


### Features

* add internal/diag trace context, spans and diagnostic file writer ([#100](https://github.com/jamestelfer/crush-acp-bridge/issues/100)) ([8fcebc2](https://github.com/jamestelfer/crush-acp-bridge/commit/8fcebc21f7f79a185ab8294dc7e879b58a04cd9b))
* add the diagnose-crush-acp-bridge skill and point CLI usage to it ([#106](https://github.com/jamestelfer/crush-acp-bridge/issues/106)) ([ddc4062](https://github.com/jamestelfer/crush-acp-bridge/commit/ddc40628f27a8bca0e728897d61ad080f4fc9e8f))
* align release pipeline, installer, and documentation ([#37](https://github.com/jamestelfer/crush-acp-bridge/issues/37)) ([daf5ef8](https://github.com/jamestelfer/crush-acp-bridge/commit/daf5ef88150cf2244013f62b3cfd5af0354e27e6))
* answer questions through a handler with a chat fallback ([#54](https://github.com/jamestelfer/crush-acp-bridge/issues/54)) ([7da36ce](https://github.com/jamestelfer/crush-acp-bridge/commit/7da36cef49e1db50aadae450801073b54dd854f0))
* ask Crush's questions in the editor ([#30](https://github.com/jamestelfer/crush-acp-bridge/issues/30)) ([80b14f2](https://github.com/jamestelfer/crush-acp-bridge/commit/80b14f24365621d7f7cfcaa38c254224ae17f57b))
* ask form-capable editors the whole question batch as one form ([#56](https://github.com/jamestelfer/crush-acp-bridge/issues/56)) ([7cafebc](https://github.com/jamestelfer/crush-acp-bridge/commit/7cafebc2e0fa62670179d4669e2e7a0ff6ccee7d))
* attribute every ACP message to its span via _meta.traceparent ([#103](https://github.com/jamestelfer/crush-acp-bridge/issues/103)) ([46110f6](https://github.com/jamestelfer/crush-acp-bridge/commit/46110f649d45aaefeecbd211b741b1ff95d33fb7))
* build elicitation forms, guard credentials and map responses ([#55](https://github.com/jamestelfer/crush-acp-bridge/issues/55)) ([4cd4267](https://github.com/jamestelfer/crush-acp-bridge/commit/4cd426727647746f678dba1e77bf19b0ee0838d2))
* decode question confirm text and resolution, add answer notes ([#53](https://github.com/jamestelfer/crush-acp-bridge/issues/53)) ([b95416d](https://github.com/jamestelfer/crush-acp-bridge/commit/b95416d982ae38563653918809260ecb29ff013a))
* enforce logging and diagnostics invariants with golangci-lint ([#105](https://github.com/jamestelfer/crush-acp-bridge/issues/105)) ([f5776a6](https://github.com/jamestelfer/crush-acp-bridge/commit/f5776a63a8259dc2b1d6777cc7e45bb7e7b7dcd6))
* initial project from go-project ([a3dc082](https://github.com/jamestelfer/crush-acp-bridge/commit/a3dc0820cfbb55fe6eec6b415b04826e1d93ece5))
* inject the build version from version.txt ([#80](https://github.com/jamestelfer/crush-acp-bridge/issues/80)) ([7603fd8](https://github.com/jamestelfer/crush-acp-bridge/commit/7603fd88defe72d324ff2963d5bfa22432662363))
* keep a turn alive across an event-stream drop ([#28](https://github.com/jamestelfer/crush-acp-bridge/issues/28)) ([f431a5b](https://github.com/jamestelfer/crush-acp-bridge/commit/f431a5b4c1df95d396733eb1d4afc04527309fdf))
* record Crush HTTP calls and event streams as diagnostic spans ([#102](https://github.com/jamestelfer/crush-acp-bridge/issues/102)) ([f882a72](https://github.com/jamestelfer/crush-acp-bridge/commit/f882a72ff2e96887ea697404da525bdf2b6dea6b))
* report missing provider credentials clearly ([#32](https://github.com/jamestelfer/crush-acp-bridge/issues/32)) ([dfac9cd](https://github.com/jamestelfer/crush-acp-bridge/commit/dfac9cd0a5d464dd59b5e7ede19cf42c95a3f4d0))
* route Crush events to turn, tool-call, permission and question spans ([#104](https://github.com/jamestelfer/crush-acp-bridge/issues/104)) ([d3757bd](https://github.com/jamestelfer/crush-acp-bridge/commit/d3757bd69c9fec80f2cb8fa583d5cc28d76f3556))
* run Crush as an ACP agent through Crush's shared server ([#18](https://github.com/jamestelfer/crush-acp-bridge/issues/18)) ([1f608ff](https://github.com/jamestelfer/crush-acp-bridge/commit/1f608ffc5d825d0a971c0056bef66ad07e34daf0))
* send image and embedded-resource prompts to Crush as attachments ([#29](https://github.com/jamestelfer/crush-acp-bridge/issues/29)) ([fa3abdb](https://github.com/jamestelfer/crush-acp-bridge/commit/fa3abdbe756351db741b87e9799ca9d22a148f4f))
* write diagnostics to a per-process file and remove stderr logging ([#101](https://github.com/jamestelfer/crush-acp-bridge/issues/101)) ([6a48f53](https://github.com/jamestelfer/crush-acp-bridge/commit/6a48f531b4adbf1b93d071a3480cf4eee7417d93))


### Bug Fixes

* announce tool calls before sending updates or prompts ([#99](https://github.com/jamestelfer/crush-acp-bridge/issues/99)) ([657f8c7](https://github.com/jamestelfer/crush-acp-bridge/commit/657f8c7158c712217d19c0fc6c57433c65b09907))
* delete the empty sessions editor probes leave in Crush ([#26](https://github.com/jamestelfer/crush-acp-bridge/issues/26)) ([f0dd1d0](https://github.com/jamestelfer/crush-acp-bridge/commit/f0dd1d05124d765e6603a42f8dafe3963276c625))
* **deps:** update actions/setup-go action to v7.1.0 ([#1](https://github.com/jamestelfer/crush-acp-bridge/issues/1)) ([2e2ab1e](https://github.com/jamestelfer/crush-acp-bridge/commit/2e2ab1e71870a041c80476dfb2761349101b2dd8))
* **deps:** update dependency goreleaser to v2.20.3 ([#35](https://github.com/jamestelfer/crush-acp-bridge/issues/35)) ([5eb6cd0](https://github.com/jamestelfer/crush-acp-bridge/commit/5eb6cd05246d7a2eabf9e92570b3ae4056a7a31b))
* **deps:** update go dependencies ([#19](https://github.com/jamestelfer/crush-acp-bridge/issues/19)) ([ffcac9d](https://github.com/jamestelfer/crush-acp-bridge/commit/ffcac9d741370d93c2f20a1c81fe784c60a3a72e))
* **deps:** update jdx/mise-action action to v5 ([#2](https://github.com/jamestelfer/crush-acp-bridge/issues/2)) ([23ac501](https://github.com/jamestelfer/crush-acp-bridge/commit/23ac5013097649bd64ff98f0c81df87feb5a91d7))
* **deps:** update jdx/mise-action action to v5.3.0 ([#49](https://github.com/jamestelfer/crush-acp-bridge/issues/49)) ([579afb1](https://github.com/jamestelfer/crush-acp-bridge/commit/579afb1982f2ebf8ee848bc7b61854c332c84777))
* **deps:** update module github.com/tidwall/gjson to v1.20.6 ([#48](https://github.com/jamestelfer/crush-acp-bridge/issues/48)) ([26dafbe](https://github.com/jamestelfer/crush-acp-bridge/commit/26dafbed36819ab53ed579416614c1ad3cef5be0))
* **deps:** update module github.com/tidwall/pretty to v1.3.1 ([#59](https://github.com/jamestelfer/crush-acp-bridge/issues/59)) ([f361247](https://github.com/jamestelfer/crush-acp-bridge/commit/f361247cb7a163a6c449bc16ac3dd4e95692ff01))
* **deps:** update node.js to v26 ([#22](https://github.com/jamestelfer/crush-acp-bridge/issues/22)) ([5210e51](https://github.com/jamestelfer/crush-acp-bridge/commit/5210e51b824ec7bd0e57fadc6a88fc05a5c5cb49))
* refuse a Unix socket whose server runs as another user ([#21](https://github.com/jamestelfer/crush-acp-bridge/issues/21)) ([48a6a1c](https://github.com/jamestelfer/crush-acp-bridge/commit/48a6a1c9264fefef49f1f4277ab2e081fae2c2d1))
* remove a --managed server's cache directory once it exits ([#24](https://github.com/jamestelfer/crush-acp-bridge/issues/24)) ([66ad4ee](https://github.com/jamestelfer/crush-acp-bridge/commit/66ad4ee60aee7279f4de00ad6dd5e874182c1d48))
