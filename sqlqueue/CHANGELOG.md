# Changelog

## [0.2.0](https://github.com/afluem/carrier/compare/sqlqueue/v0.1.2...sqlqueue/v0.2.0) (2026-12-04)


### ⚠ BREAKING CHANGES

* read smtp replies by class, keep valid mx records, api

### Fixed

* read smtp replies by class, keep valid mx records, api ([71b2e78](https://github.com/afluem/carrier/commit/71b2e785420c36fe62f172754e2ba9abae838def))

## [0.1.2](https://github.com/afluem/carrier/compare/sqlqueue/v0.1.1...sqlqueue/v0.1.2) (2026-12-04)


### Fixed

* **queue:** db clock for leases, no writes after close ([b748bf0](https://github.com/afluem/carrier/commit/b748bf0e0352c2bd96aaaaf25b15d9e5bd127273))

## [0.1.1](https://github.com/afluem/carrier/compare/sqlqueue/v0.1.0...sqlqueue/v0.1.1) (2026-12-03)


### Fixed

* **sqlqueue:** store a repeated deferral once ([f4d9e92](https://github.com/afluem/carrier/commit/f4d9e9239092d1895c6a4ef124b2e85b80927068))

## 0.1.0 (2026-12-03)


### Added

* add sqlqueue, a PostgreSQL queue ([66fa99e](https://github.com/afluem/carrier/commit/66fa99e40fe9b8d3255b6fb219717aa6f1bf8685))
* **sqlqueue:** require carrier v0.4.0 ([1b720d6](https://github.com/afluem/carrier/commit/1b720d6fe117b855202621ded5c862d49d69268a))
