# deploy

- `dev/`：本地开发与压测环境（PG18、MySQL 8、Redis 7、MinIO）——P0-02。
- `compose/`：单机/HA Compose——P5~P6。
- `helm/`：K8s 部署——P5~P6。
- `packaging/`：deb/rpm 安装包与 systemd 单元——P5~P6。

前端构建产物由后端二进制 embed 或 Nginx 托管，前端源码在独立仓库 `cc-team-vue`。
