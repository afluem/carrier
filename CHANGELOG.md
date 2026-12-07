# Changelog

## [0.5.0](https://github.com/afluem/carrier/compare/v0.4.2...v0.5.0) (2026-12-07)


### ⚠ BREAKING CHANGES

* refuse undeliverable items and engine misconfiguration early
* enforce rate ceiling on forced items and add Outlook RP rules
* read smtp replies by class, keep valid mx records, api

### Added

* refuse undeliverable items and engine misconfiguration early ([a651bb4](https://github.com/afluem/carrier/commit/a651bb458e31b56a149851c1b4a8af434648d4a2))


### Fixed

* enforce rate ceiling on forced items and add Outlook RP rules ([c021821](https://github.com/afluem/carrier/commit/c021821313d9b219ee730a208fc3b69f97d7ba78))
* guard zero values and align test helpers with their docs ([8841f2f](https://github.com/afluem/carrier/commit/8841f2fa889ee884cc6cebc714a1fec235ad5f33))
* read smtp replies by class, keep valid mx records, api ([71b2e78](https://github.com/afluem/carrier/commit/71b2e785420c36fe62f172754e2ba9abae838def))
* stop slow destinations from stalling run ([313b4ce](https://github.com/afluem/carrier/commit/313b4ce59f5054b2226ff2879eb2c1cd83d127fe))

## [0.4.2](https://github.com/afluem/carrier/compare/v0.4.1...v0.4.2) (2026-12-04)


### Fixed

* **queue:** db clock for leases, no writes after close ([b748bf0](https://github.com/afluem/carrier/commit/b748bf0e0352c2bd96aaaaf25b15d9e5bd127273))


### Performance

* **spoolqueue:** read item files in parallel at Open ([b8f7acf](https://github.com/afluem/carrier/commit/b8f7acfb3da8e545fe58d752f879c22d71dcb76e))

## [0.4.1](https://github.com/afluem/carrier/compare/v0.4.0...v0.4.1) (2026-12-03)


### Fixed

* count buffered bytes against MaxReply ([a4a6fcf](https://github.com/afluem/carrier/commit/a4a6fcfad6ce8d875cd1e4b6c51a269e3e614c9e))
* match TLS policy hosts by ASCII case only ([a82fc15](https://github.com/afluem/carrier/commit/a82fc1560cb229dac93bb0a87c6a06eac3ef9836))
* send QUIT without holding the outcome ([658cbfd](https://github.com/afluem/carrier/commit/658cbfdcf3a799e86fba8227cee12f5f7f18cb46))
* **spoolqueue:** skip unreadable items in Claim ([e63dc0b](https://github.com/afluem/carrier/commit/e63dc0bb3d0050101cf17b6f3616bff20e24456f))
* **sqlqueue:** store a repeated deferral once ([f4d9e92](https://github.com/afluem/carrier/commit/f4d9e9239092d1895c6a4ef124b2e85b80927068))


### Performance

* **spoolqueue:** claim from an index, not a scan ([d6d4165](https://github.com/afluem/carrier/commit/d6d41657a444638bd920c4fa1b84d2547bb06538))

## [0.4.0](https://github.com/afluem/carrier/compare/v0.3.0...v0.4.0) (2026-12-03)


### Added

* add an in-memory queue as memqueue ([d8a5be0](https://github.com/afluem/carrier/commit/d8a5be0a97dbaebd96b212e9474779197f2be842))
* add spoolqueue, a durable queue on disk ([1503895](https://github.com/afluem/carrier/commit/150389552ecaf0cc4408b23106090bfc01ee7a90))
* add sqlqueue, a PostgreSQL queue ([66fa99e](https://github.com/afluem/carrier/commit/66fa99e40fe9b8d3255b6fb219717aa6f1bf8685))

## [0.3.0](https://github.com/afluem/carrier/compare/v0.2.0...v0.3.0) (2026-12-03)


### ⚠ BREAKING CHANGES

* refuse non-public destination addresses
* fence stale claims with Item.Claim

### Added

* cap addresses and sessions per attempt ([a39dafc](https://github.com/afluem/carrier/commit/a39dafcef964e6e75ac2c8295db4e55ec65a9a93))
* fence stale claims with Item.Claim ([6ccbc79](https://github.com/afluem/carrier/commit/6ccbc79b0a69e0be17d339821982f513a7909088))
* preview an override without applying it ([27838f7](https://github.com/afluem/carrier/commit/27838f7568113ad9d2c0ae8d3e8e71c213728fbe))
* refuse non-public destination addresses ([c4ad0be](https://github.com/afluem/carrier/commit/c4ad0be34066f9fce683ca83b9c6379ebaeedd7e))


### Fixed

* cap each SMTP reply at 64 KiB ([41a2847](https://github.com/afluem/carrier/commit/41a28476a20f577e27740dd980579a734fb739a7))
* close idle sessions past IdleTimeout in sweep ([7a651c2](https://github.com/afluem/carrier/commit/7a651c246e29816621870ffa5c76d6613dd402a8))
* cut a path's rate once per throttle pause ([cd3a83b](https://github.com/afluem/carrier/commit/cd3a83b10db7c10780d7c31aaf672e34678c8f44))
* let a started transaction finish on shutdown ([c48d1b0](https://github.com/afluem/carrier/commit/c48d1b0d60eccdf837a9de467cda44224f1359a3))
* refuse a message with a bare carriage return ([cddea2b](https://github.com/afluem/carrier/commit/cddea2b40ea7e4637d4c62f7143f3c0cc85e2982))
* send QUIT to idle sessions at once ([485e2b3](https://github.com/afluem/carrier/commit/485e2b3294fc595b92440b01e53012824ae38bad))
* wait between Record retries on the Engine clock ([99ad060](https://github.com/afluem/carrier/commit/99ad060599c08c752110234da2c124505bd293b5))

## [0.2.0](https://github.com/afluem/carrier/compare/v0.1.0...v0.2.0) (2026-12-03)


### ⚠ BREAKING CHANGES

* audit override changes with cause and actor
* version snapshots and report restore changes
* scope overrides and refuse unknown paths

### Added

* add an Admit hook for shared limits ([976051f](https://github.com/afluem/carrier/commit/976051f09b2131ec3b5b29d509deea35067a4ec0))
* add carriertest and a dial hook ([6078893](https://github.com/afluem/carrier/commit/6078893cc4f79e7b5bb67d9d4696089592d87905))
* add override keys and SetOverrides ([f2d6fb7](https://github.com/afluem/carrier/commit/f2d6fb7851c2db63a3d17e97108a5ca98b683db7))
* audit override changes with cause and actor ([90a4cfe](https://github.com/afluem/carrier/commit/90a4cfeda073fea87f069882579fe341ac1f7791))
* bound the wait for a session per attempt ([433f741](https://github.com/afluem/carrier/commit/433f7411572c1e5dc86f3db221b62b9ceb501e72))
* forget paths unused for a day ([d17729b](https://github.com/afluem/carrier/commit/d17729be964e0f2c4fd18b6f92a6491f1f9d1a03))
* inject the clock and randomness ([3887965](https://github.com/afluem/carrier/commit/3887965422f2eee61cc6d581153240ec2ac3cd22))
* keep a rolling batch in flight in Run ([3128614](https://github.com/afluem/carrier/commit/3128614f3924df7f83e8c2aeda00c92b39696d57))
* move a source between nodes ([507aa48](https://github.com/afluem/carrier/commit/507aa480277484bc5789fc0ac030d54a382a2952))
* report what changed while a node was down ([9e7f97c](https://github.com/afluem/carrier/commit/9e7f97c2fa1693a5d50546a2fb6203f664683d27))
* retry Record and report its failure ([1f2cce7](https://github.com/afluem/carrier/commit/1f2cce79424853fefc6fd4724cdf4544897359ac))
* say what binds a path and when it recovers ([eb8eea1](https://github.com/afluem/carrier/commit/eb8eea1d524c83dd51e76019c8ef90a1139545b7))
* say why each outcome came to its status ([b68d63e](https://github.com/afluem/carrier/commit/b68d63ea3a7c961b66bc02429d6b7f6d72d9ac9a))
* scope overrides and refuse unknown paths ([d284899](https://github.com/afluem/carrier/commit/d2848997ad87f68bbf0ad069374ab364a9f6631f))
* version snapshots and report restore changes ([c87ec0d](https://github.com/afluem/carrier/commit/c87ec0de7beb7a26d196ddd6681aefe97f7606f7))


### Fixed

* close sessions in use after Close ([dcd5548](https://github.com/afluem/carrier/commit/dcd55480af17a2aa80a3d170a4ec98f903dab023))
* defer mixed rcpt refusals and end on 421 ([55d83d0](https://github.com/afluem/carrier/commit/55d83d0752ac603f2cd9af9ba4d685a022a44931))
* do not resend after a lost end of data reply ([bc10892](https://github.com/afluem/carrier/commit/bc10892aec6c2f1c51d26d11d87c4b85920d6390))
* keep overrides binding on forced items ([ed5e544](https://github.com/afluem/carrier/commit/ed5e544ad2856eb7759039fe6be51b28b3627f21))
* refuse a helo name that could inject commands ([56c17a7](https://github.com/afluem/carrier/commit/56c17a72328217241a4db069dccb5a33577fcef8))
* refuse non-finite and sub-floor override rates ([ba6c93c](https://github.com/afluem/carrier/commit/ba6c93cdea6f9fae75a6d4de1ff23fde583d2473))

## 0.1.0 (2026-12-02)


### ⚠ BREAKING CHANGES

* key paths by provider table and mx site

### Added

* add adaptive rate and overrides per path ([8f2db6f](https://github.com/afluem/carrier/commit/8f2db6fc9f054c8df0ce6fb97e0b804d2743fbcc))
* add adaptive shaping per source and provider ([0dc17c0](https://github.com/afluem/carrier/commit/0dc17c0f5f549ee04efad63fdfe1e8fc0e955795))
* add engine with session reuse and limits ([a4652f2](https://github.com/afluem/carrier/commit/a4652f28ae04ba4734d65295fdc42e42d17e822d))
* add forced items and route deferral ([34dc1e3](https://github.com/afluem/carrier/commit/34dc1e3ad80625a3ac9a0a104bea9793e190f59a))
* add path state snapshot and restore ([a29ec45](https://github.com/afluem/carrier/commit/a29ec45dd8455302e6396f7cd26a83420a9d289a))
* add queue conformance suite and outcome signal ([d368e24](https://github.com/afluem/carrier/commit/d368e2457fda26eb13113eb38301b220afee6ec2))
* add smtp sessions and mx lookup ([6510c88](https://github.com/afluem/carrier/commit/6510c88edde1b3a50d58116d569e10ce4356289b))
* add tls policies and rfc 8460 results ([f055819](https://github.com/afluem/carrier/commit/f0558191e4193189964f1fbe3fcb77aca4f9bbb6))
* key paths by provider table and mx site ([21f49a7](https://github.com/afluem/carrier/commit/21f49a7c4efefc96814cd9ae79287c421fafedd7))
