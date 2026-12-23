# 使用固定的 Alpine 3.22 Go 镜像作为构建阶段，避免 latest 标签带来的不确定漏洞基线
FROM golang:1.25-alpine3.22 AS builder

# 设置工作目录
WORKDIR /app

# 安装构建和 HTTPS 所需的证书
RUN apk --no-cache add ca-certificates

# 复制 go.mod 和 go.sum 文件
COPY go.mod go.sum ./

# 下载依赖
RUN go mod download

# 复制源代码
COPY . .

# 构建 Go 应用，禁用 CGO，确保静态链接
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o ipquery .
# RUN CGO_ENABLED=0 GOOS=dawin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o ipquery .

# 使用空镜像运行静态二进制，避免操作系统组件及其漏洞
FROM scratch

# 设置工作目录
WORKDIR /app/

# 复制可执行文件、翻译资源和 CA 证书
COPY --from=builder /app/ipquery ./ipquery
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

# 暴露应用端口（根据你的应用修改端口号）
EXPOSE 8080

# 运行时需挂载数据库文件，例如：
# -v ./IP2LOCATION-LITE-DB11.BIN:/app/IP2LOCATION-LITE-DB11.BIN
# -v ./dbip-city-lite.mmdb:/app/dbip-city-lite.mmdb
# -v ./zh-CN.json:/app/zh-CN.json

# 运行应用
CMD ["./ipquery"]