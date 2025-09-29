// Intentionally triggers a CUDA illegal memory access to induce an NVML XID event.
// Build:   nvcc -O0 -g -o xid_oob xid_oob.cu
// Run:     CUDA_VISIBLE_DEVICES=0 ./xid_oob   (optionally with CUDA_VISIBLE_DEVICES to target a GPU)
// Warning: Run only on a test machine; can disrupt running GPU workloads.

#include <cstdio>
#include <cuda_runtime.h>
#include <unistd.h>
#include <assert.h>

// Stronger, deterministic illegal access: write through a null device pointer.
__global__ void trigger_illegal_null() {
    volatile int* p = (int*)0x0; // volatile to prevent optimization away
    p[0] = 42;
}

// Backup: classic out-of-bounds on a small allocation (may not always fault).
__global__ void oob_far(int* buf, size_t N) {
    size_t idx = blockIdx.x * blockDim.x + threadIdx.x;
    buf[idx + N + 1024] = 1;
}

int main() {
    // Initialize CUDA context early
    cudaFree(0);

    // Launch the deterministic illegal access
    trigger_illegal_null<<<1,1>>>();

    // Check immediate async launch status
    cudaError_t err = cudaGetLastError();
    printf("post-launch error: %s\n", cudaGetErrorString(err));

    // Synchronize to catch device-side fault
    err = cudaDeviceSynchronize();
    printf("cudaDeviceSynchronize: %s\n", cudaGetErrorString(err));

    // Keep process alive briefly so the driver emits the XID and your exporter reads it
    sleep(2);

    // Also try the OOB variant if you want to experiment further (commented out):
    // int* d = nullptr; const size_t N = 256;
    // if (cudaMalloc(&d, N * sizeof(int)) == cudaSuccess) {
    //     dim3 block(256), grid(1024);
    //     oob_far<<<grid, block>>>(d, N);
    //     printf("oob_far post-launch: %s\n", cudaGetErrorString(cudaGetLastError()));
    //     printf("oob_far sync: %s\n", cudaGetErrorString(cudaDeviceSynchronize()));
    //     cudaFree(d);
    // }

    return 0;
}

