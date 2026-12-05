//go:build windows

package nvmlnative

import "github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"

type vgpuOps struct{}

// collectVGPU is a no-op on Windows (host vGPU metrics are Linux-only).
func (b *Backend) collectVGPU(_ device, _ string, _ *collect.Extras) bool {
	_ = b.vgpu

	return true
}
