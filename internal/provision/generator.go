package provision

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// GenerateBundle writes a complete, software-defined Linux provisioning & deployment bundle to outDir.
func GenerateBundle(outDir string, in PlanInput) ([]string, error) {
	plan := BuildPlan(in)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}

	var created []string
	writeFile := func(name, content string, perm os.FileMode) error {
		p := filepath.Join(outDir, name)
		if err := os.WriteFile(p, []byte(content), perm); err != nil {
			return err
		}
		created = append(created, p)
		return nil
	}

	// 1. plan-summary.json
	planJSON, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFile("plan-summary.json", string(planJSON)+"\n", 0o644); err != nil {
		return nil, err
	}

	// 2. provision-volumes.sh (supports pure software mode or raw JBOD XFS mounting)
	if err := writeFile("provision-volumes.sh", RenderProvisionScript(plan), 0o755); err != nil {
		return nil, err
	}

	// 3. petavault.service (systemd unit)
	if err := writeFile("petavault.service", RenderSystemdUnit(plan), 0o644); err != nil {
		return nil, err
	}

	// 4. docker-compose.yml
	if err := writeFile("docker-compose.yml", RenderDockerCompose(plan), 0o644); err != nil {
		return nil, err
	}

	// 5. nginx-tls.conf
	if err := writeFile("nginx-tls.conf", RenderNginxConfig(), 0o644); err != nil {
		return nil, err
	}

	return created, nil
}

// RenderProvisionScript generates a ready-to-run bash provisioning script for the planned pool.
func RenderProvisionScript(plan PlanResult) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# PetaVault Software-Defined 1 PB Cloud Storage Provisioning Script\n")
	b.WriteString(fmt.Sprintf("# Target Usable Capacity : %d GB (%.2f PB)\n", plan.TargetUsableGB, plan.TargetUsablePB))
	b.WriteString(fmt.Sprintf("# Erasure Coding Profile : Reed-Solomon %d+%d (%.1f%% efficiency, tolerates %d failures)\n",
		plan.Input.DataShards, plan.Input.ParityShards, plan.StorageEfficiencyPct, plan.FaultTolerance))
	b.WriteString(fmt.Sprintf("# Software Volumes       : %d volumes x %d GB quota\n", plan.RecommendedVolumes, plan.PerVolumeQuotaGB))
	b.WriteString("set -euo pipefail\n\n")
	b.WriteString("MODE=\"${1:-software}\"\n")
	b.WriteString("POOL_DIR=\"${POOL_DIR:-/var/lib/petavault}\"\n")
	b.WriteString("PETAVAULT_BIN=\"${PETAVAULT_BIN:-petavault}\"\n\n")
	b.WriteString("echo \"==> Provisioning PetaVault pool at ${POOL_DIR} (mode=${MODE})\"\n")
	b.WriteString("mkdir -p \"${POOL_DIR}/volumes\"\n\n")
	b.WriteString("if [[ \"${MODE}\" == \"disks\" ]]; then\n")
	b.WriteString("  shift || true\n")
	b.WriteString("  if [[ $# -lt " + fmt.Sprintf("%d", plan.StripeWidth) + " ]]; then\n")
	b.WriteString("    echo \"Usage: $0 disks /dev/sdX1 /dev/sdX2 ... (need at least " + fmt.Sprintf("%d", plan.StripeWidth) + " block devices)\"\n")
	b.WriteString("    exit 1\n")
	b.WriteString("  fi\n")
	b.WriteString("  VOL_PATHS=()\n")
	b.WriteString("  IDX=1\n")
	b.WriteString("  for DEV in \"$@\"; do\n")
	b.WriteString("    MNT=$(printf \"%s/volumes/vol-%02d\" \"${POOL_DIR}\" \"${IDX}\")\n")
	b.WriteString("    mkdir -p \"${MNT}\"\n")
	b.WriteString("    echo \"Formatting ${DEV} with XFS (no hardware RAID required)...\"\n")
	b.WriteString("    mkfs.xfs -f -L \"pv_vol_${IDX}\" \"${DEV}\"\n")
	b.WriteString("    mount -o noatime,nodiratime,logbufs=8,logbsize=256k \"${DEV}\" \"${MNT}\"\n")
	b.WriteString("    UUID=$(blkid -s UUID -o value \"${DEV}\")\n")
	b.WriteString("    echo \"UUID=${UUID} ${MNT} xfs defaults,noatime,nodiratime,nofail 0 2\" >> /etc/fstab\n")
	b.WriteString("    VOL_PATHS+=(\"${MNT}\")\n")
	b.WriteString("    IDX=$((IDX + 1))\n")
	b.WriteString("  done\n")
	b.WriteString("  JOINED=$(IFS=,; echo \"${VOL_PATHS[*]}\")\n")
	b.WriteString(fmt.Sprintf("  \"${PETAVAULT_BIN}\" init --dir \"${POOL_DIR}\" --capacity-gb %d --data-shards %d --parity-shards %d --chunk-mb %d --volume-paths \"${JOINED}\"\n",
		plan.TargetUsableGB, plan.Input.DataShards, plan.Input.ParityShards, plan.Input.ChunkSizeMB))
	b.WriteString("else\n")
	b.WriteString("  echo \"Initializing pure software-defined thin-provisioned pool...\"\n")
	b.WriteString(fmt.Sprintf("  \"${PETAVAULT_BIN}\" init --dir \"${POOL_DIR}\" --capacity-gb %d --data-shards %d --parity-shards %d --volumes %d --chunk-mb %d\n",
		plan.TargetUsableGB, plan.Input.DataShards, plan.Input.ParityShards, plan.RecommendedVolumes, plan.Input.ChunkSizeMB))
	b.WriteString("fi\n\n")
	b.WriteString("echo \"==> Done! Start server with:\"\n")
	b.WriteString("echo \"    ${PETAVAULT_BIN} serve --dir ${POOL_DIR} --addr :8080 --s3-addr :9000\"\n")
	return b.String()
}

// RenderSystemdUnit generates a hardened systemd unit file for production Linux deployments.
func RenderSystemdUnit(plan PlanResult) string {
	return fmt.Sprintf(`[Unit]
Description=PetaVault Software-Defined Petabyte Cloud Storage (%d GB / RS %d+%d)
After=network-online.target local-fs.target
Wants=network-online.target

[Service]
Type=simple
User=petavault
Group=petavault
ExecStart=/usr/local/bin/petavault serve --dir /var/lib/petavault --addr 0.0.0.0:8080 --s3-addr 0.0.0.0:9000
Restart=on-failure
RestartSec=3
LimitNOFILE=1048576
LimitNPROC=65536
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
`, plan.TargetUsableGB, plan.Input.DataShards, plan.Input.ParityShards)
}

// RenderDockerCompose generates a docker-compose.yml for containerized software-defined deployment.
func RenderDockerCompose(plan PlanResult) string {
	return fmt.Sprintf(`services:
  petavault:
    image: golang:1.24-alpine
    container_name: petavault-1pb
    working_dir: /app
    command: >
      sh -c "go build -o /usr/local/bin/petavault ./cmd/petavault &&
      ([ -f /data/petavault.json ] || petavault init --dir /data --capacity-gb %d --data-shards %d --parity-shards %d --volumes %d --chunk-mb %d) &&
      petavault serve --dir /data --addr 0.0.0.0:8080 --s3-addr 0.0.0.0:9000"
    ports:
      - "8080:8080"   # Web Drive UI & Storage Ops API
      - "9000:9000"   # S3-Compatible Object Storage Endpoint
    volumes:
      - .:/app:ro
      - petavault_data:/data
    ulimits:
      nofile:
        soft: 1048576
        hard: 1048576
    restart: unless-stopped

volumes:
  petavault_data:
`, plan.TargetUsableGB, plan.Input.DataShards, plan.Input.ParityShards, plan.RecommendedVolumes, plan.Input.ChunkSizeMB)
}

// RenderNginxConfig generates an Nginx reverse-proxy configuration optimized for large streaming uploads.
func RenderNginxConfig() string {
	return `# PetaVault Reverse Proxy (Web Drive UI + S3 API)
server {
    listen 443 ssl http2;
    server_name drive.example.com;

    # Allow multi-terabyte streaming uploads without buffering to disk
    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}

server {
    listen 443 ssl http2;
    server_name s3.example.com;

    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;
    ignore_invalid_headers off;

    location / {
        proxy_pass http://127.0.0.1:9000;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
`
}
