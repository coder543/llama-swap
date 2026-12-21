//go:build darwin && arm64 && cgo

package router

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework Metal -framework IOKit
#import <Metal/Metal.h>
#import <IOKit/IOKitLib.h>
#import <mach/mach.h>
#import <sys/sysctl.h>

static int metal_memory(uint64_t *limit, uint64_t *used, uint64_t *available, uint64_t *elastic, uint64_t *wired) {
    @autoreleasepool {
        id<MTLDevice> device = MTLCreateSystemDefaultDevice();
        if (!device.hasUnifiedMemory) return 0;
        *limit = device.recommendedMaxWorkingSetSize;
        io_service_t gpu = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching("IOGPU"));
        if (!gpu) return 0;
        NSDictionary *stats = CFBridgingRelease(IORegistryEntryCreateCFProperty(gpu, CFSTR("PerformanceStatistics"), kCFAllocatorDefault, 0));
        IOObjectRelease(gpu);
        NSNumber *usage = stats[@"Alloc system memory"];
        if (![usage isKindOfClass:NSNumber.class]) return 0;
        *used = usage.unsignedLongLongValue;

        vm_statistics64_data_t vm;
        mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
        mach_port_t host = mach_host_self();
        kern_return_t kr = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&vm, &count);
        mach_port_deallocate(mach_task_self(), host);
        uint64_t physical;
        size_t len = sizeof(physical);
        if (kr != KERN_SUCCESS || sysctlbyname("hw.memsize", &physical, &len, NULL, 0)) return 0;
        *wired = (uint64_t)vm.wire_count * vm_kernel_page_size;
        uint64_t pinned = ((uint64_t)vm.wire_count + vm.compressor_page_count) * vm_kernel_page_size;
        *elastic = physical > pinned ? physical - pinned : 0;
        *available = ((uint64_t)vm.free_count - MIN(vm.free_count, vm.speculative_count) + vm.external_page_count) * vm_kernel_page_size;
        int pressure = 0;
        len = sizeof(pressure);
        if (sysctlbyname("kern.memorystatus_vm_pressure_level", &pressure, &len, NULL, 0) || pressure != DISPATCH_MEMORYPRESSURE_NORMAL)
            *elastic = MIN(*elastic, *available);
        return *limit > 0;
    }
}
*/
import "C"

import "errors"

func sampleMetal() (metalSample, error) {
	var limit, used, available, elastic, wired C.uint64_t
	if C.metal_memory(&limit, &used, &available, &elastic, &wired) == 0 {
		return metalSample{}, errors.New("could not read unified Metal and host memory counters")
	}
	return metalSample{int(limit >> 20), int(used >> 20), min(int(available>>20), int(elastic>>20)), int(elastic >> 20), int(wired >> 20)}, nil
}
