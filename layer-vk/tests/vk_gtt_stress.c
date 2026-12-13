#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <vulkan/vulkan.h>

/*
 * vk_gtt_stress verifies live inside a Kubernetes pod that libvk_amd_apu_dra.so:
 * 1. Clamps reported Vulkan memory heaps to AMD_APU_DRA_GTT_LIMIT_BYTES.
 * 2. Returns VK_ERROR_OUT_OF_DEVICE_MEMORY before exceeding the pod's DRA GTT slice.
 */
int main(void) {
    setvbuf(stdout, NULL, _IONBF, 0);
    setvbuf(stderr, NULL, _IONBF, 0);
    const char *limit_env = getenv("AMD_APU_DRA_GTT_LIMIT_BYTES");
    uint64_t limit_bytes = limit_env ? strtoull(limit_env, NULL, 10) : 0;
    printf("vk_gtt_stress: AMD_APU_DRA_GTT_LIMIT_BYTES=%llu (%llu MiB)\n",
           (unsigned long long)limit_bytes,
           (unsigned long long)(limit_bytes / (1024ULL * 1024ULL)));

    VkApplicationInfo app = {
        .sType = VK_STRUCTURE_TYPE_APPLICATION_INFO,
        .pApplicationName = "vk-gtt-stress",
        .apiVersion = VK_API_VERSION_1_2,
    };
    VkInstanceCreateInfo ici = {
        .sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO,
        .pApplicationInfo = &app,
    };
    VkInstance inst = VK_NULL_HANDLE;
    VkResult res = vkCreateInstance(&ici, NULL, &inst);
    if (res != VK_SUCCESS) {
        fprintf(stderr, "vkCreateInstance failed: %d\n", res);
        return 1;
    }

    uint32_t dev_count = 0;
    vkEnumeratePhysicalDevices(inst, &dev_count, NULL);
    if (dev_count == 0) {
        fprintf(stderr, "no Vulkan physical devices found\n");
        return 1;
    }
    VkPhysicalDevice *devs = calloc(dev_count, sizeof(VkPhysicalDevice));
    vkEnumeratePhysicalDevices(inst, &dev_count, devs);

    VkPhysicalDevice chosen = VK_NULL_HANDLE;
    for (uint32_t i = 0; i < dev_count; i++) {
        VkPhysicalDeviceProperties props;
        vkGetPhysicalDeviceProperties(devs[i], &props);
        printf("device[%u]: %s vendor=0x%04x device=0x%04x type=%d\n",
               i, props.deviceName, props.vendorID, props.deviceID, props.deviceType);
        if (props.vendorID == 0x1002) {
            chosen = devs[i];
            break;
        }
    }
    if (chosen == VK_NULL_HANDLE) {
        chosen = devs[0];
    }
    free(devs);

    VkPhysicalDeviceMemoryProperties2 props2 = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_MEMORY_PROPERTIES_2,
    };
    vkGetPhysicalDeviceMemoryProperties2(chosen, &props2);
    for (uint32_t h = 0; h < props2.memoryProperties.memoryHeapCount; h++) {
        printf("heap[%u]: size=%llu MiB flags=0x%x\n",
               h,
               (unsigned long long)(props2.memoryProperties.memoryHeaps[h].size / (1024ULL * 1024ULL)),
               props2.memoryProperties.memoryHeaps[h].flags);
        if (limit_bytes > 0 && props2.memoryProperties.memoryHeaps[h].size > limit_bytes) {
            fprintf(stderr, "ERROR: heap[%u] size %llu exceeds DRA limit %llu\n",
                    h,
                    (unsigned long long)props2.memoryProperties.memoryHeaps[h].size,
                    (unsigned long long)limit_bytes);
            return 2;
        }
    }

    /* Pick a host-visible or device-local memory type */
    uint32_t mem_type = 0;
    for (uint32_t t = 0; t < props2.memoryProperties.memoryTypeCount; t++) {
        VkMemoryPropertyFlags f = props2.memoryProperties.memoryTypes[t].propertyFlags;
        if ((f & VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT) != 0) {
            mem_type = t;
            break;
        }
    }

    float qprio = 1.0f;
    VkDeviceQueueCreateInfo qci = {
        .sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO,
        .queueFamilyIndex = 0,
        .queueCount = 1,
        .pQueuePriorities = &qprio,
    };
    VkDeviceCreateInfo dci = {
        .sType = VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO,
        .queueCreateInfoCount = 1,
        .pQueueCreateInfos = &qci,
    };
    VkDevice dev = VK_NULL_HANDLE;
    res = vkCreateDevice(chosen, &dci, NULL, &dev);
    if (res != VK_SUCCESS) {
        fprintf(stderr, "vkCreateDevice failed: %d\n", res);
        return 1;
    }

    const uint64_t chunk = 32ULL * 1024 * 1024; /* 32 MiB */
    const int max_chunks = 64;
    VkDeviceMemory allocs[64];
    int allocated_chunks = 0;
    VkResult last_res = VK_SUCCESS;

    for (int i = 0; i < max_chunks; i++) {
        VkMemoryAllocateInfo mai = {
            .sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
            .allocationSize = chunk,
            .memoryTypeIndex = mem_type,
        };
        last_res = vkAllocateMemory(dev, &mai, NULL, &allocs[i]);
        if (last_res != VK_SUCCESS) {
            printf("allocation %d (+32 MiB) stopped with VkResult=%d after %d MiB allocated\n",
                   i, last_res, allocated_chunks * 32);
            break;
        }
        allocated_chunks++;
    }

    for (int i = 0; i < allocated_chunks; i++) {
        vkFreeMemory(dev, allocs[i], NULL);
    }
    vkDestroyDevice(dev, NULL);
    vkDestroyInstance(inst, NULL);

    if (last_res != VK_ERROR_OUT_OF_DEVICE_MEMORY) {
        fprintf(stderr, "FAIL: expected VK_ERROR_OUT_OF_DEVICE_MEMORY (-2), got %d\n", last_res);
        return 3;
    }
    if (limit_bytes > 0 && (uint64_t)allocated_chunks * chunk > limit_bytes) {
        fprintf(stderr, "FAIL: allocated %llu bytes exceeding limit %llu\n",
                (unsigned long long)((uint64_t)allocated_chunks * chunk),
                (unsigned long long)limit_bytes);
        return 4;
    }
    printf("vk_gtt_stress: PASS (hard cap hit at %d MiB with VK_ERROR_OUT_OF_DEVICE_MEMORY)\n",
           allocated_chunks * 32);
    return 0;
}
