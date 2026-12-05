# Changelog

## [0.2.0](https://github.com/uubk/local-volume-csi/compare/v0.1.0...v0.2.0) (2026-12-05)


### Features

* **api:** human-readable sizes and usage percentages in kubectl columns ([#16](https://github.com/uubk/local-volume-csi/issues/16)) ([5fc4ea6](https://github.com/uubk/local-volume-csi/commit/5fc4ea69f0beb9cc9cae55f2f57ceeb4c1edc66cd8f6428a9ea343e2edbdae72))
* create missing pool roots on the node ([#14](https://github.com/uubk/local-volume-csi/issues/14)) ([346e8c8](https://github.com/uubk/local-volume-csi/commit/346e8c82d7fcac879b3b659129a4737c4f180e28bb8e008866630c3b39d3c687))
* Improve preflight command to support checking the cluster preconditions ([#9](https://github.com/uubk/local-volume-csi/issues/9)) ([013fc89](https://github.com/uubk/local-volume-csi/commit/013fc89f8a529caa8254b5381a5a57340ca0b75768455286082ef0688672bdc7))


### Bug fixes

* **node:** stop writing the xfs_quota projection on a read-only /etc ([#15](https://github.com/uubk/local-volume-csi/issues/15)) ([bd1471a](https://github.com/uubk/local-volume-csi/commit/bd1471a9fa664da2199d0ea79f1d30d3987214885f829230d0299c0fda9c8499))


### CI

* group Dependabot updates into one PR per ecosystem ([#11](https://github.com/uubk/local-volume-csi/issues/11)) ([947825f](https://github.com/uubk/local-volume-csi/commit/947825f628f07e0bbe8b22a6d41c077bfde47d4a3a2772acece2596648481e38))
* **pr-title:** run on pull_request instead of pull_request_target ([#18](https://github.com/uubk/local-volume-csi/issues/18)) ([1b37ac2](https://github.com/uubk/local-volume-csi/commit/1b37ac273930f2fb1be08adbcdc59ce9fc778ab7363a21c44ea4a54207783b4c))
