#define _GNU_SOURCE
#include <assert.h>
#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <vulkan/vk_layer.h>
#include <vulkan/vulkan.h>

/* Mock dispatchable Vulkan handles where the first pointer is the dispatch table key. */
typedef struct {
    void *dispatch_key;
} fake_handle_t;

static fake_handle_t g_fake_instance = { &g_fake_instance };
static fake_handle_t g_fake_physdev = { &g_fake_instance };
static fake_handle_t g_fake_device = { &g_fake_device };

static float g_observed_queue_priority = -1.0f;
static VkQueueGlobalPriorityKHR g_observed_global_priority = VK_QUEUE_GLOBAL_PRIORITY_REALTIME_KHR;
static uint64_t g_mock_alloc_counter = 1;
static int g_mock_alloc_calls = 0;
static uint32_t g_last_alloc_mem_type = 999;

static VKAPI_ATTR VkResult VKAPI_CALL mock_CreateInstance(
    const VkInstanceCreateInfo *pCreateInfo,
    const VkAllocationCallbacks *pAllocator,
    VkInstance *pInstance
) {
    (void)pCreateInfo;
    (void)pAllocator;
    *pInstance = (VkInstance)&g_fake_instance;
    return VK_SUCCESS;
}

static VKAPI_ATTR void VKAPI_CALL mock_DestroyInstance(VkInstance instance, const VkAllocationCallbacks *pAllocator) {
    (void)instance;
    (void)pAllocator;
}

static VKAPI_ATTR void VKAPI_CALL mock_GetPhysicalDeviceMemoryProperties(
    VkPhysicalDevice physicalDevice,
    VkPhysicalDeviceMemoryProperties *pMemoryProperties
) {
    (void)physicalDevice;
    memset(pMemoryProperties, 0, sizeof(*pMemoryProperties));
    pMemoryProperties->memoryHeapCount = 2;
    pMemoryProperties->memoryHeaps[0].size = 256ULL * 1024 * 1024;
    pMemoryProperties->memoryHeaps[0].flags = VK_MEMORY_HEAP_DEVICE_LOCAL_BIT;
    pMemoryProperties->memoryHeaps[1].size = 2048ULL * 1024 * 1024;
    pMemoryProperties->memoryHeaps[1].flags = 0;
    /* Mirror RADV APU memory types: DEVICE_LOCAL (heap 0) + WC/cached pure GTT (heap 1). */
    pMemoryProperties->memoryTypeCount = 4;
    pMemoryProperties->memoryTypes[0].heapIndex = 0;
    pMemoryProperties->memoryTypes[0].propertyFlags = VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT;
    pMemoryProperties->memoryTypes[1].heapIndex = 0;
    pMemoryProperties->memoryTypes[1].propertyFlags =
        VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT | VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT | VK_MEMORY_PROPERTY_HOST_COHERENT_BIT;
    pMemoryProperties->memoryTypes[2].heapIndex = 1;
    pMemoryProperties->memoryTypes[2].propertyFlags =
        VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT | VK_MEMORY_PROPERTY_HOST_COHERENT_BIT;
    pMemoryProperties->memoryTypes[3].heapIndex = 1;
    pMemoryProperties->memoryTypes[3].propertyFlags =
        VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT | VK_MEMORY_PROPERTY_HOST_COHERENT_BIT | VK_MEMORY_PROPERTY_HOST_CACHED_BIT;
}

static VKAPI_ATTR void VKAPI_CALL mock_GetPhysicalDeviceMemoryProperties2(
    VkPhysicalDevice physicalDevice,
    VkPhysicalDeviceMemoryProperties2 *pMemoryProperties
) {
    mock_GetPhysicalDeviceMemoryProperties(physicalDevice, &pMemoryProperties->memoryProperties);
    VkBaseOutStructure *cur = (VkBaseOutStructure *)pMemoryProperties->pNext;
    while (cur) {
        if (cur->sType == VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_MEMORY_BUDGET_PROPERTIES_EXT) {
            VkPhysicalDeviceMemoryBudgetPropertiesEXT *b = (VkPhysicalDeviceMemoryBudgetPropertiesEXT *)cur;
            b->heapBudget[0] = 256ULL * 1024 * 1024;
            b->heapUsage[0] = 0;
            b->heapBudget[1] = 2048ULL * 1024 * 1024;
            b->heapUsage[1] = 0;
        }
        cur = cur->pNext;
    }
}

static VKAPI_ATTR VkResult VKAPI_CALL mock_CreateDevice(
    VkPhysicalDevice physicalDevice,
    const VkDeviceCreateInfo *pCreateInfo,
    const VkAllocationCallbacks *pAllocator,
    VkDevice *pDevice
) {
    (void)physicalDevice;
    (void)pAllocator;
    assert(pCreateInfo->queueCreateInfoCount == 1);
    g_observed_queue_priority = pCreateInfo->pQueueCreateInfos[0].pQueuePriorities[0];
    const VkBaseInStructure *qn = (const VkBaseInStructure *)pCreateInfo->pQueueCreateInfos[0].pNext;
    while (qn) {
        if (qn->sType == VK_STRUCTURE_TYPE_DEVICE_QUEUE_GLOBAL_PRIORITY_CREATE_INFO_KHR) {
            const VkDeviceQueueGlobalPriorityCreateInfoKHR *gp =
                (const VkDeviceQueueGlobalPriorityCreateInfoKHR *)qn;
            g_observed_global_priority = gp->globalPriority;
        }
        qn = qn->pNext;
    }
    *pDevice = (VkDevice)&g_fake_device;
    return VK_SUCCESS;
}

static VKAPI_ATTR void VKAPI_CALL mock_DestroyDevice(VkDevice device, const VkAllocationCallbacks *pAllocator) {
    (void)device;
    (void)pAllocator;
}

static VKAPI_ATTR VkResult VKAPI_CALL mock_AllocateMemory(
    VkDevice device,
    const VkMemoryAllocateInfo *pAllocateInfo,
    const VkAllocationCallbacks *pAllocator,
    VkDeviceMemory *pMemory
) {
    (void)device;
    (void)pAllocator;
    g_mock_alloc_calls++;
    g_last_alloc_mem_type = pAllocateInfo->memoryTypeIndex;
    *pMemory = (VkDeviceMemory)(uintptr_t)(g_mock_alloc_counter++);
    return VK_SUCCESS;
}

static VKAPI_ATTR void VKAPI_CALL mock_FreeMemory(
    VkDevice device,
    VkDeviceMemory memory,
    const VkAllocationCallbacks *pAllocator
) {
    (void)device;
    (void)memory;
    (void)pAllocator;
}

static VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL mock_gdpa(VkDevice device, const char *pName) {
    (void)device;
    if (strcmp(pName, "vkDestroyDevice") == 0) return (PFN_vkVoidFunction)mock_DestroyDevice;
    if (strcmp(pName, "vkAllocateMemory") == 0) return (PFN_vkVoidFunction)mock_AllocateMemory;
    if (strcmp(pName, "vkFreeMemory") == 0) return (PFN_vkVoidFunction)mock_FreeMemory;
    return NULL;
}

static VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL mock_gipa(VkInstance instance, const char *pName) {
    (void)instance;
    if (strcmp(pName, "vkCreateInstance") == 0) return (PFN_vkVoidFunction)mock_CreateInstance;
    if (strcmp(pName, "vkDestroyInstance") == 0) return (PFN_vkVoidFunction)mock_DestroyInstance;
    if (strcmp(pName, "vkGetPhysicalDeviceMemoryProperties") == 0) return (PFN_vkVoidFunction)mock_GetPhysicalDeviceMemoryProperties;
    if (strcmp(pName, "vkGetPhysicalDeviceMemoryProperties2") == 0) return (PFN_vkVoidFunction)mock_GetPhysicalDeviceMemoryProperties2;
    if (strcmp(pName, "vkCreateDevice") == 0) return (PFN_vkVoidFunction)mock_CreateDevice;
    return NULL;
}

int main(int argc, char **argv) {
    const char *lib_path = (argc > 1) ? argv[1] : "./libvk_amd_apu_dra.so";
    setenv("AMD_APU_DRA_GTT_LIMIT_BYTES", "134217728", 1); /* 128 MiB */
    setenv("AMD_APU_DRA_VRAM_LIMIT_BYTES", "16777216", 1); /* 16 MiB */
    setenv("AMD_APU_DRA_QUEUE_PRIORITY", "low", 1);

    void *handle = dlopen(lib_path, RTLD_NOW);
    if (!handle) {
        fprintf(stderr, "dlopen failed: %s\n", dlerror());
        return 1;
    }

    PFN_vkNegotiateLoaderLayerInterfaceVersion negotiate =
        (PFN_vkNegotiateLoaderLayerInterfaceVersion)dlsym(handle, "vkNegotiateLoaderLayerInterfaceVersion");
    assert(negotiate != NULL);

    VkNegotiateLayerInterface neg = {
        .sType = LAYER_NEGOTIATE_INTERFACE_STRUCT,
        .pNext = NULL,
        .loaderLayerInterfaceVersion = 2,
    };
    assert(negotiate(&neg) == VK_SUCCESS);
    assert(neg.pfnGetInstanceProcAddr != NULL);
    assert(neg.pfnGetDeviceProcAddr != NULL);

    /* 1. CreateInstance through layer */
    VkLayerInstanceLink inst_link = {
        .pNext = NULL,
        .pfnNextGetInstanceProcAddr = mock_gipa,
    };
    VkLayerInstanceCreateInfo inst_chain = {
        .sType = VK_STRUCTURE_TYPE_LOADER_INSTANCE_CREATE_INFO,
        .pNext = NULL,
        .function = VK_LAYER_LINK_INFO,
        .u.pLayerInfo = &inst_link,
    };
    VkInstanceCreateInfo ici = {
        .sType = VK_STRUCTURE_TYPE_INSTANCE_CREATE_INFO,
        .pNext = &inst_chain,
    };
    PFN_vkCreateInstance create_inst = (PFN_vkCreateInstance)neg.pfnGetInstanceProcAddr(VK_NULL_HANDLE, "vkCreateInstance");
    VkInstance inst = VK_NULL_HANDLE;
    assert(create_inst(&ici, NULL, &inst) == VK_SUCCESS);

    /* 2. Memory properties and VK_EXT_memory_budget must be capped to 128 MiB */
    PFN_vkGetPhysicalDeviceMemoryProperties2 get_props2 =
        (PFN_vkGetPhysicalDeviceMemoryProperties2)neg.pfnGetInstanceProcAddr(inst, "vkGetPhysicalDeviceMemoryProperties2");
    VkPhysicalDeviceMemoryBudgetPropertiesEXT budget = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_MEMORY_BUDGET_PROPERTIES_EXT,
    };
    VkPhysicalDeviceMemoryProperties2 props2 = {
        .sType = VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_MEMORY_PROPERTIES_2,
        .pNext = &budget,
    };
    get_props2((VkPhysicalDevice)&g_fake_physdev, &props2);
    assert(props2.memoryProperties.memoryHeaps[1].size == 128ULL * 1024 * 1024);
    assert(budget.heapBudget[1] == 128ULL * 1024 * 1024);

    /* 3. CreateDevice must clamp queue priority to 0.25 and global priority to LOW */
    VkLayerDeviceLink dev_link = {
        .pNext = NULL,
        .pfnNextGetInstanceProcAddr = mock_gipa,
        .pfnNextGetDeviceProcAddr = mock_gdpa,
    };
    VkLayerDeviceCreateInfo dev_chain = {
        .sType = VK_STRUCTURE_TYPE_LOADER_DEVICE_CREATE_INFO,
        .pNext = NULL,
        .function = VK_LAYER_LINK_INFO,
        .u.pLayerInfo = &dev_link,
    };
    float prio = 1.0f;
    VkDeviceQueueGlobalPriorityCreateInfoKHR gp = {
        .sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_GLOBAL_PRIORITY_CREATE_INFO_KHR,
        .pNext = NULL,
        .globalPriority = VK_QUEUE_GLOBAL_PRIORITY_HIGH_KHR,
    };
    VkDeviceQueueCreateInfo qci = {
        .sType = VK_STRUCTURE_TYPE_DEVICE_QUEUE_CREATE_INFO,
        .pNext = &gp,
        .queueFamilyIndex = 0,
        .queueCount = 1,
        .pQueuePriorities = &prio,
    };
    VkDeviceCreateInfo dci = {
        .sType = VK_STRUCTURE_TYPE_DEVICE_CREATE_INFO,
        .pNext = &dev_chain,
        .queueCreateInfoCount = 1,
        .pQueueCreateInfos = &qci,
    };
    PFN_vkCreateDevice create_dev = (PFN_vkCreateDevice)neg.pfnGetInstanceProcAddr(inst, "vkCreateDevice");
    VkDevice dev = VK_NULL_HANDLE;
    assert(create_dev((VkPhysicalDevice)&g_fake_physdev, &dci, NULL, &dev) == VK_SUCCESS);
    assert(g_observed_queue_priority <= 0.2501f);
    assert(g_observed_global_priority == VK_QUEUE_GLOBAL_PRIORITY_LOW_KHR);

    /* 4. AllocateMemory must use cached quota even if env changes after device creation */
    setenv("AMD_APU_DRA_GTT_LIMIT_BYTES", "1073741824", 1);
    PFN_vkAllocateMemory alloc_mem = (PFN_vkAllocateMemory)neg.pfnGetDeviceProcAddr(dev, "vkAllocateMemory");
    PFN_vkFreeMemory free_mem = (PFN_vkFreeMemory)neg.pfnGetDeviceProcAddr(dev, "vkFreeMemory");

    VkMemoryAllocateInfo mai = {
        .sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
        .allocationSize = 64ULL * 1024 * 1024,
        .memoryTypeIndex = 0,
    };
    VkDeviceMemory m1 = VK_NULL_HANDLE, m2 = VK_NULL_HANDLE, m3 = VK_NULL_HANDLE;
    /* 64 MiB DEVICE_LOCAL exceeds 16 MiB VRAM quota -> must spill to pure-GTT mt=2 (WC GTT) */
    assert(alloc_mem(dev, &mai, NULL, &m1) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 2);
    assert(alloc_mem(dev, &mai, NULL, &m2) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 2);
    /* Third 64 MiB allocation exceeds 128 MiB GTT cap and must NOT reach downstream ICD */
    int calls_before = g_mock_alloc_calls;
    assert(alloc_mem(dev, &mai, NULL, &m3) == VK_ERROR_OUT_OF_DEVICE_MEMORY);
    assert(g_mock_alloc_calls == calls_before);

    /* Host-pointer imports (VK_EXT_external_memory_host) must count against GTT quota */
    VkImportMemoryHostPointerInfoEXT hp_info = {
        .sType = VK_STRUCTURE_TYPE_IMPORT_MEMORY_HOST_POINTER_INFO_EXT,
        .pNext = NULL,
        .handleType = VK_EXTERNAL_MEMORY_HANDLE_TYPE_HOST_ALLOCATION_BIT_EXT,
        .pHostPointer = (void *)0x100000,
    };
    VkMemoryAllocateInfo mai_host = {
        .sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
        .pNext = &hp_info,
        .allocationSize = 64ULL * 1024 * 1024,
        .memoryTypeIndex = 0,
    };
    VkDeviceMemory mh = VK_NULL_HANDLE;
    calls_before = g_mock_alloc_calls;
    assert(alloc_mem(dev, &mai_host, NULL, &mh) == VK_ERROR_OUT_OF_DEVICE_MEMORY);
    assert(g_mock_alloc_calls == calls_before);

    /* Freeing m1 frees 64 MiB, allowing host-pointer import within quota and releasing on free */
    free_mem(dev, m1, NULL);
    assert(alloc_mem(dev, &mai_host, NULL, &mh) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 0);
    assert(alloc_mem(dev, &mai, NULL, &m3) == VK_ERROR_OUT_OF_DEVICE_MEMORY);
    free_mem(dev, mh, NULL);
    assert(alloc_mem(dev, &mai, NULL, &m3) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 2);

    free_mem(dev, m2, NULL);
    free_mem(dev, m3, NULL);

    /* 5. Small DEVICE_LOCAL allocations within 16 MiB VRAM quota stay on mt=0; dedicated images beyond 16 MiB fail */
    VkMemoryAllocateInfo mai_small = {
        .sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
        .allocationSize = 12ULL * 1024 * 1024,
        .memoryTypeIndex = 0,
    };
    VkDeviceMemory vs1 = VK_NULL_HANDLE, vs2 = VK_NULL_HANDLE, vs_img = VK_NULL_HANDLE;
    assert(alloc_mem(dev, &mai_small, NULL, &vs1) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 0);
    /* Second 12 MiB buffer overflows 16 MiB VRAM -> spills to pure-GTT mt=2 */
    assert(alloc_mem(dev, &mai_small, NULL, &vs2) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 2);
    /* Dedicated VkImage exceeding remaining 4 MiB VRAM cannot spill -> rejected with OOM */
    VkMemoryDedicatedAllocateInfo ded_img = {
        .sType = VK_STRUCTURE_TYPE_MEMORY_DEDICATED_ALLOCATE_INFO,
        .pNext = NULL,
        .image = (VkImage)(uintptr_t)0xdeadbeef,
        .buffer = VK_NULL_HANDLE,
    };
    VkMemoryAllocateInfo mai_img = {
        .sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
        .pNext = &ded_img,
        .allocationSize = 8ULL * 1024 * 1024,
        .memoryTypeIndex = 0,
    };
    calls_before = g_mock_alloc_calls;
    assert(alloc_mem(dev, &mai_img, NULL, &vs_img) == VK_ERROR_OUT_OF_DEVICE_MEMORY);
    assert(g_mock_alloc_calls == calls_before);
    /* Freeing vs1 releases 12 MiB VRAM so the 8 MiB dedicated image now succeeds on mt=0 */
    free_mem(dev, vs1, NULL);
    assert(alloc_mem(dev, &mai_img, NULL, &vs_img) == VK_SUCCESS);
    assert(g_last_alloc_mem_type == 0);
    free_mem(dev, vs2, NULL);
    free_mem(dev, vs_img, NULL);

    PFN_vkDestroyDevice destroy_dev = (PFN_vkDestroyDevice)neg.pfnGetDeviceProcAddr(dev, "vkDestroyDevice");
    PFN_vkDestroyInstance destroy_inst = (PFN_vkDestroyInstance)neg.pfnGetInstanceProcAddr(inst, "vkDestroyInstance");
    destroy_dev(dev, NULL);
    destroy_inst(inst, NULL);
    dlclose(handle);

    printf("layer_unit_test: PASS\n");
    return 0;
}
