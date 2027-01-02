# Changelog

## [0.3.2](https://github.com/jfroy/immich-skylight/compare/v0.3.1...v0.3.2) (2027-01-02)


### Bug Fixes

* **deps:** update module github.com/ogen-go/ogen to v1.27.0 ([#31](https://github.com/jfroy/immich-skylight/issues/31)) ([8b48e74](https://github.com/jfroy/immich-skylight/commit/8b48e74d26a531e17c0d6b739a7333a4843951ca))
* **deps:** update module go.yaml.in/yaml/v3 to v4 ([18e5fad](https://github.com/jfroy/immich-skylight/commit/18e5fad7081de2d2cfcbd7c093d9de8f95330855))
* **deps:** update module go.yaml.in/yaml/v3 to v4 ([#42](https://github.com/jfroy/immich-skylight/issues/42)) ([f87886f](https://github.com/jfroy/immich-skylight/commit/f87886f2eeaaa447be1916977a92ef69c8eb2943))
* **recommender:** keep SQLite temporary data in memory ([1f907d5](https://github.com/jfroy/immich-skylight/commit/1f907d51809dad5b77ac787062463b7713ad7a2e))

## [0.3.1](https://github.com/jfroy/immich-skylight/compare/v0.3.0...v0.3.1) (2027-01-01)


### Bug Fixes

* **sync:** space out passes triggered by webhooks ([41e86cf](https://github.com/jfroy/immich-skylight/commit/41e86cfa6ad4e8cad2437dca0d0184916dc1a8b6))

## [0.3.0](https://github.com/jfroy/immich-skylight/compare/v0.2.1...v0.3.0) (2027-01-01)


### ⚠ BREAKING CHANGES

* Immich 4.0 or later is required.

### Features

* add photo recommender and require Immich 4.0 ([#29](https://github.com/jfroy/immich-skylight/issues/29)) ([502c0ec](https://github.com/jfroy/immich-skylight/commit/502c0ec4a80d9180374116a68e71c4e633dc1e3b))
* **recommender:** send all inference through a LiteLLM gateway ([#34](https://github.com/jfroy/immich-skylight/issues/34)) ([718c808](https://github.com/jfroy/immich-skylight/commit/718c80894a711a0c621355351a58a2725f019eb0))


### Bug Fixes

* **deploy:** run vLLM 0.36.0 and keep the VLM's JSON compact ([#35](https://github.com/jfroy/immich-skylight/issues/35)) ([a5c6847](https://github.com/jfroy/immich-skylight/commit/a5c6847ab4cd82b00e11bac6633466ce475e954b))
* **deps:** update module golang.org/x/image to v0.49.0 ([#32](https://github.com/jfroy/immich-skylight/issues/32)) ([d1b30fe](https://github.com/jfroy/immich-skylight/commit/d1b30fe3b305590a25690f64ea8f57b908409fef))

## [0.2.1](https://github.com/jfroy/immich-skylight/compare/v0.2.0...v0.2.1) (2026-12-21)


### Bug Fixes

* **deps:** update go module directive to v1.27.5 ([#23](https://github.com/jfroy/immich-skylight/issues/23)) ([5819132](https://github.com/jfroy/immich-skylight/commit/5819132ec0279ef6c9391ad11a232c6854a39984))
* **deps:** update golang:1.27.5-bookworm docker digest to c86144c ([#27](https://github.com/jfroy/immich-skylight/issues/27)) ([38d090a](https://github.com/jfroy/immich-skylight/commit/38d090a67bcc359d15a57a086ee5ab69f06ddb7a))
* **deps:** update golang:1.27.5-bookworm docker digest to d1bc0f0 ([#26](https://github.com/jfroy/immich-skylight/issues/26)) ([dc5ede9](https://github.com/jfroy/immich-skylight/commit/dc5ede9d375613dd3693a245553a6a24729cf80e))
* **deps:** update golang:1.27.5-bookworm docker digest to d545147 ([#28](https://github.com/jfroy/immich-skylight/issues/28)) ([f458663](https://github.com/jfroy/immich-skylight/commit/f458663d608310eff07869a2ed4b18e9a96ad200))
* **deps:** update module github.com/prometheus/client_golang to v1.25.0 ([#16](https://github.com/jfroy/immich-skylight/issues/16)) ([a63a4c6](https://github.com/jfroy/immich-skylight/commit/a63a4c6ccdea0a2b3aea5a10f5693360854bf914))
* **deps:** update module github.com/sebrandon1/go-skylight to v0.2.13 ([#10](https://github.com/jfroy/immich-skylight/issues/10)) ([de58285](https://github.com/jfroy/immich-skylight/commit/de5828560a8c10e41e9b784e6fc2c789fa75898f))
* **deps:** update module github.com/sebrandon1/go-skylight to v0.2.14 ([#25](https://github.com/jfroy/immich-skylight/issues/25)) ([670e784](https://github.com/jfroy/immich-skylight/commit/670e784355286f4c3db520bea9848a34aee6ff52))
* **deps:** update module go.opentelemetry.io/otel/sdk to v1.47.0 [security] ([#19](https://github.com/jfroy/immich-skylight/issues/19)) ([f559930](https://github.com/jfroy/immich-skylight/commit/f559930f6623195362854a00bb308212a93215a2))
* **deps:** update module modernc.org/sqlite to v1.64.0 ([#11](https://github.com/jfroy/immich-skylight/issues/11)) ([0e9e8bf](https://github.com/jfroy/immich-skylight/commit/0e9e8bf858a67b84373273c0b7c6f0b404ced4a4))
* **deps:** update opentelemetry-go monorepo ([#12](https://github.com/jfroy/immich-skylight/issues/12)) ([ead6b6d](https://github.com/jfroy/immich-skylight/commit/ead6b6da961aeae286da2cbbe684b653b7a4748a))
* **deps:** update opentelemetry-go-contrib monorepo ([#14](https://github.com/jfroy/immich-skylight/issues/14)) ([0746a0c](https://github.com/jfroy/immich-skylight/commit/0746a0c400cf610116c5c3bd7ca660ad98a870aa))
