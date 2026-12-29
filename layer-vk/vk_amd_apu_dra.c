#define _GNU_SOURCE
#include <pthread.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <vulkan/vk_layer.h>
#include <vulkan/vulkan.h>

#define LAYER_NAME "VK_LAYER_AMD_APU_DRA"
#define MAX_INSTANCES 32
#define MAX_DEVICES 32
#define ALLOC_TABLE_BUCKETS 1024

typedef struct {
    void *key;
    VkInstance instance;
    PFN_vkGetInstanceProcAddr get_instance_proc_addr;
    PFN_vkDestroyInstance destroy_instance;
    PFN_vkGetPhysicalDeviceMemoryProperties get_mem_props;
    PFN_vkGetPhysicalDeviceMemoryProperties2 get_mem_props2;
    PFN_vkGetPhysicalDeviceMemoryProperties2 get_mem_props2_khr;
    PFN_vkCreateDevice create_device;

    uint64_t gtt_limit_bytes;
    float queue_priority_cap;
    VkQueueGlobalPriorityKHR global_priority_cap;
} instance_entry_t;

typedef struct alloc_node {
    VkDeviceMemory memory;
    VkDeviceSize size;
    struct alloc_node *next;
} alloc_node_t;

typedef struct {
    void *key;
    VkDevice device;
    PFN_vkGetDeviceProcAddr get_device_proc_addr;
    PFN_vkDestroyDevice destroy_device;
    PFN_vkAllocateMemory allocate_memory;
    PFN_vkFreeMemory free_memory;

    uint64_t gtt_limit_bytes;
    _Atomic uint64_t allocated_bytes;
    pthread_mutex_t alloc_lock;
    bool alloc_lock_init;
    alloc_node_t *buckets[ALLOC_TABLE_BUCKETS];
} device_entry_t;

static pthread_mutex_t g_lock = PTHREAD_MUTEX_INITIALIZER;
static instance_entry_t g_instances[MAX_INSTANCES];
static device_entry_t g_devices[MAX_DEVICES];
static _Atomic uint64_t g_total_allocated_bytes = 0;

static uint64_t read_env_u64(const char *name) {
    const char *v = getenv(name);
    if (!v || !*v) {
        return 0;
    }
    char *end = NULL;
    unsigned long long parsed = strtoull(v, &end, 10);
    if (end == v) {
        return 0;
    }
    return (uint64_t)parsed;
}

static uint64_t read_gtt_limit_bytes(void) {
    return read_env_u64("AMD_APU_DRA_GTT_LIMIT_BYTES");
}

static float read_queue_priority_cap(void) {
    const char *p = getenv("AMD_APU_DRA_QUEUE_PRIORITY");
    if (!p || !*p) {
        return 1.0f;
    }
    if (strcmp(p, "low") == 0 || strcmp(p, "batch") == 0) {
        return 0.25f;
    }
    if (strcmp(p, "normal") == 0 || strcmp(p, "interactive") == 0) {
        return 0.75f;
    }
    return 1.0f;
}

static VkQueueGlobalPriorityKHR read_global_priority_cap(void) {
    const char *p = getenv("AMD_APU_DRA_QUEUE_PRIORITY");
    if (!p || !*p) {
        return VK_QUEUE_GLOBAL_PRIORITY_HIGH_KHR;
    }
    if (strcmp(p, "low") == 0 || strcmp(p, "batch") == 0) {
        return VK_QUEUE_GLOBAL_PRIORITY_LOW_KHR;
    }
    if (strcmp(p, "normal") == 0 || strcmp(p, "interactive") == 0) {
        return VK_QUEUE_GLOBAL_PRIORITY_MEDIUM_KHR;
    }
    return VK_QUEUE_GLOBAL_PRIORITY_HIGH_KHR;
}

static void *dispatch_key(const void *obj) {
    return *(void *const *)obj;
}

static size_t mem_bucket(VkDeviceMemory mem) {
    uint64_t v = (uint64_t)(uintptr_t)mem;
    v ^= v >> 33;
    v *= 0xff51afd7ed558ccdULL;
    v ^= v >> 33;
    return (size_t)(v % ALLOC_TABLE_BUCKETS);
}

static instance_entry_t *find_instance_locked(void *key) {
    for (size_t i = 0; i < MAX_INSTANCES; i++) {
        if (g_instances[i].key == key) {
            return &g_instances[i];
        }
    }
    return NULL;
}

static instance_entry_t *alloc_instance_locked(void *key) {
    instance_entry_t *existing = find_instance_locked(key);
    if (existing) {
        return existing;
    }
    for (size_t i = 0; i < MAX_INSTANCES; i++) {
        if (g_instances[i].key == NULL) {
            memset(&g_instances[i], 0, sizeof(g_instances[i]));
            g_instances[i].key = key;
            return &g_instances[i];
        }
    }
    return NULL;
}

static device_entry_t *find_device_locked(void *key) {
    for (size_t i = 0; i < MAX_DEVICES; i++) {
        if (g_devices[i].key == key) {
            return &g_devices[i];
        }
    }
    return NULL;
}

static device_entry_t *alloc_device_locked(void *key) {
    device_entry_t *existing = find_device_locked(key);
    if (existing) {
        return existing;
    }
    for (size_t i = 0; i < MAX_DEVICES; i++) {
        if (g_devices[i].key == NULL) {
            memset(&g_devices[i], 0, sizeof(g_devices[i]));
            g_devices[i].key = key;
            pthread_mutex_init(&g_devices[i].alloc_lock, NULL);
            g_devices[i].alloc_lock_init = true;
            atomic_store_explicit(&g_devices[i].allocated_bytes, 0, memory_order_relaxed);
            return &g_devices[i];
        }
    }
    return NULL;
}

static bool atomic_try_reserve(uint64_t req_size, uint64_t gtt_limit, uint64_t *observed_cur) {
    uint64_t cur = atomic_load_explicit(&g_total_allocated_bytes, memory_order_relaxed);
    for (;;) {
        if (gtt_limit > 0 && (req_size > gtt_limit || cur > gtt_limit - req_size)) {
            if (observed_cur) {
                *observed_cur = cur;
            }
            return false;
        }
        uint64_t next = cur + req_size;
        if (atomic_compare_exchange_weak_explicit(
                &g_total_allocated_bytes, &cur, next, memory_order_acq_rel, memory_order_relaxed)) {
            return true;
        }
    }
}

static void atomic_release_bytes(_Atomic uint64_t *counter, uint64_t amount) {
    uint64_t cur = atomic_load_explicit(counter, memory_order_relaxed);
    for (;;) {
        uint64_t next = cur >= amount ? (cur - amount) : 0;
        if (atomic_compare_exchange_weak_explicit(
                counter, &cur, next, memory_order_acq_rel, memory_order_relaxed)) {
            return;
        }
    }
}

static void free_device_alloc_table(device_entry_t *dev) {
    if (dev->alloc_lock_init) {
        pthread_mutex_lock(&dev->alloc_lock);
    }
    for (size_t i = 0; i < ALLOC_TABLE_BUCKETS; i++) {
        alloc_node_t *cur = dev->buckets[i];
        while (cur) {
            alloc_node_t *next = cur->next;
            free(cur);
            cur = next;
        }
        dev->buckets[i] = NULL;
    }
    uint64_t dev_alloc = atomic_exchange_explicit(&dev->allocated_bytes, 0, memory_order_acq_rel);
    atomic_release_bytes(&g_total_allocated_bytes, dev_alloc);
    if (dev->alloc_lock_init) {
        pthread_mutex_unlock(&dev->alloc_lock);
        pthread_mutex_destroy(&dev->alloc_lock);
        dev->alloc_lock_init = false;
    }
}

static VkLayerInstanceCreateInfo *find_instance_chain_info(const VkInstanceCreateInfo *pCreateInfo) {
    VkLayerInstanceCreateInfo *chain = (VkLayerInstanceCreateInfo *)pCreateInfo->pNext;
    while (chain) {
        if (chain->sType == VK_STRUCTURE_TYPE_LOADER_INSTANCE_CREATE_INFO &&
            chain->function == VK_LAYER_LINK_INFO) {
            return chain;
        }
        chain = (VkLayerInstanceCreateInfo *)chain->pNext;
    }
    return NULL;
}

static VkLayerDeviceCreateInfo *find_device_chain_info(const VkDeviceCreateInfo *pCreateInfo) {
    VkLayerDeviceCreateInfo *chain = (VkLayerDeviceCreateInfo *)pCreateInfo->pNext;
    while (chain) {
        if (chain->sType == VK_STRUCTURE_TYPE_LOADER_DEVICE_CREATE_INFO &&
            chain->function == VK_LAYER_LINK_INFO) {
            return chain;
        }
        chain = (VkLayerDeviceCreateInfo *)chain->pNext;
    }
    return NULL;
}

static void clamp_memory_properties(VkPhysicalDeviceMemoryProperties *props, uint64_t gtt_limit) {
    if (!props || gtt_limit == 0) {
        return;
    }
    for (uint32_t i = 0; i < props->memoryHeapCount; i++) {
        if (props->memoryHeaps[i].size > gtt_limit) {
            props->memoryHeaps[i].size = gtt_limit;
        }
    }
}

static void clamp_memory_budget_chain(void *pNext, uint64_t gtt_limit, uint64_t allocated) {
    if (!pNext || gtt_limit == 0) {
        return;
    }
    VkBaseOutStructure *cur = (VkBaseOutStructure *)pNext;
    while (cur) {
        if (cur->sType == VK_STRUCTURE_TYPE_PHYSICAL_DEVICE_MEMORY_BUDGET_PROPERTIES_EXT) {
            VkPhysicalDeviceMemoryBudgetPropertiesEXT *budget =
                (VkPhysicalDeviceMemoryBudgetPropertiesEXT *)cur;
            for (uint32_t i = 0; i < VK_MAX_MEMORY_HEAPS; i++) {
                if (budget->heapBudget[i] > gtt_limit) {
                    budget->heapBudget[i] = gtt_limit;
                }
                if (budget->heapUsage[i] < allocated && budget->heapBudget[i] > 0) {
                    budget->heapUsage[i] = allocated;
                }
                if (budget->heapUsage[i] > budget->heapBudget[i] && budget->heapBudget[i] > 0) {
                    budget->heapUsage[i] = budget->heapBudget[i];
                }
            }
        }
        cur = cur->pNext;
    }
}

static VKAPI_ATTR VkResult VKAPI_CALL dra_CreateInstance(
    const VkInstanceCreateInfo *pCreateInfo,
    const VkAllocationCallbacks *pAllocator,
    VkInstance *pInstance
) {
    VkLayerInstanceCreateInfo *chain = find_instance_chain_info(pCreateInfo);
    if (!chain || !chain->u.pLayerInfo) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }

    PFN_vkGetInstanceProcAddr next_gipa = chain->u.pLayerInfo->pfnNextGetInstanceProcAddr;
    chain->u.pLayerInfo = chain->u.pLayerInfo->pNext;

    PFN_vkCreateInstance next_create = (PFN_vkCreateInstance)next_gipa(VK_NULL_HANDLE, "vkCreateInstance");
    if (!next_create) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }

    VkResult res = next_create(pCreateInfo, pAllocator, pInstance);
    if (res != VK_SUCCESS) {
        return res;
    }

    uint64_t gtt_limit = read_gtt_limit_bytes();
    float queue_cap = read_queue_priority_cap();
    VkQueueGlobalPriorityKHR global_cap = read_global_priority_cap();

    pthread_mutex_lock(&g_lock);
    instance_entry_t *entry = alloc_instance_locked(dispatch_key(*pInstance));
    if (entry) {
        entry->instance = *pInstance;
        entry->get_instance_proc_addr = next_gipa;
        entry->destroy_instance = (PFN_vkDestroyInstance)next_gipa(*pInstance, "vkDestroyInstance");
        entry->get_mem_props = (PFN_vkGetPhysicalDeviceMemoryProperties)next_gipa(*pInstance, "vkGetPhysicalDeviceMemoryProperties");
        entry->get_mem_props2 = (PFN_vkGetPhysicalDeviceMemoryProperties2)next_gipa(*pInstance, "vkGetPhysicalDeviceMemoryProperties2");
        entry->get_mem_props2_khr = (PFN_vkGetPhysicalDeviceMemoryProperties2)next_gipa(*pInstance, "vkGetPhysicalDeviceMemoryProperties2KHR");
        entry->create_device = (PFN_vkCreateDevice)next_gipa(*pInstance, "vkCreateDevice");
        entry->gtt_limit_bytes = gtt_limit;
        entry->queue_priority_cap = queue_cap;
        entry->global_priority_cap = global_cap;
    }
    pthread_mutex_unlock(&g_lock);

    if (gtt_limit > 0) {
        fprintf(stderr, "[amd-apu-dra-vk] active: gtt_limit=%llu MiB queue_cap=%.2f\n",
                (unsigned long long)(gtt_limit / (1024ULL * 1024ULL)),
                queue_cap);
    }
    return VK_SUCCESS;
}

static VKAPI_ATTR void VKAPI_CALL dra_DestroyInstance(
    VkInstance instance,
    const VkAllocationCallbacks *pAllocator
) {
    if (instance == VK_NULL_HANDLE) {
        return;
    }
    PFN_vkDestroyInstance next_destroy = NULL;
    pthread_mutex_lock(&g_lock);
    instance_entry_t *entry = find_instance_locked(dispatch_key(instance));
    if (entry) {
        next_destroy = entry->destroy_instance;
        memset(entry, 0, sizeof(*entry));
    }
    pthread_mutex_unlock(&g_lock);

    if (next_destroy) {
        next_destroy(instance, pAllocator);
    }
}

static VKAPI_ATTR void VKAPI_CALL dra_GetPhysicalDeviceMemoryProperties(
    VkPhysicalDevice physicalDevice,
    VkPhysicalDeviceMemoryProperties *pMemoryProperties
) {
    PFN_vkGetPhysicalDeviceMemoryProperties next_fn = NULL;
    uint64_t gtt_limit = 0;
    pthread_mutex_lock(&g_lock);
    instance_entry_t *entry = find_instance_locked(dispatch_key(physicalDevice));
    if (entry) {
        next_fn = entry->get_mem_props;
        gtt_limit = entry->gtt_limit_bytes;
    }
    pthread_mutex_unlock(&g_lock);

    if (next_fn) {
        next_fn(physicalDevice, pMemoryProperties);
    }
    clamp_memory_properties(pMemoryProperties, gtt_limit);
}

static VKAPI_ATTR void VKAPI_CALL dra_GetPhysicalDeviceMemoryProperties2(
    VkPhysicalDevice physicalDevice,
    VkPhysicalDeviceMemoryProperties2 *pMemoryProperties
) {
    PFN_vkGetPhysicalDeviceMemoryProperties2 next_fn = NULL;
    uint64_t gtt_limit = 0;
    pthread_mutex_lock(&g_lock);
    instance_entry_t *entry = find_instance_locked(dispatch_key(physicalDevice));
    if (entry) {
        next_fn = entry->get_mem_props2 ? entry->get_mem_props2 : entry->get_mem_props2_khr;
        gtt_limit = entry->gtt_limit_bytes;
    }
    pthread_mutex_unlock(&g_lock);

    uint64_t allocated = atomic_load_explicit(&g_total_allocated_bytes, memory_order_relaxed);
    if (next_fn) {
        next_fn(physicalDevice, pMemoryProperties);
    }
    if (pMemoryProperties) {
        clamp_memory_properties(&pMemoryProperties->memoryProperties, gtt_limit);
        clamp_memory_budget_chain(pMemoryProperties->pNext, gtt_limit, allocated);
    }
}

static VKAPI_ATTR VkResult VKAPI_CALL dra_CreateDevice(
    VkPhysicalDevice physicalDevice,
    const VkDeviceCreateInfo *pCreateInfo,
    const VkAllocationCallbacks *pAllocator,
    VkDevice *pDevice
) {
    VkLayerDeviceCreateInfo *chain = find_device_chain_info(pCreateInfo);
    if (!chain || !chain->u.pLayerInfo) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }

    PFN_vkGetInstanceProcAddr next_gipa = chain->u.pLayerInfo->pfnNextGetInstanceProcAddr;
    PFN_vkGetDeviceProcAddr next_gdpa = chain->u.pLayerInfo->pfnNextGetDeviceProcAddr;
    chain->u.pLayerInfo = chain->u.pLayerInfo->pNext;

    PFN_vkCreateDevice next_create = (PFN_vkCreateDevice)next_gipa(VK_NULL_HANDLE, "vkCreateDevice");
    uint64_t gtt_limit = 0;
    float prio_cap = 1.0f;
    VkQueueGlobalPriorityKHR global_cap = VK_QUEUE_GLOBAL_PRIORITY_HIGH_KHR;
    bool have_inst_cfg = false;

    pthread_mutex_lock(&g_lock);
    instance_entry_t *inst = find_instance_locked(dispatch_key(physicalDevice));
    if (inst) {
        if (!next_create) {
            next_create = inst->create_device;
        }
        gtt_limit = inst->gtt_limit_bytes;
        prio_cap = inst->queue_priority_cap;
        global_cap = inst->global_priority_cap;
        have_inst_cfg = true;
    }
    pthread_mutex_unlock(&g_lock);

    if (!have_inst_cfg) {
        gtt_limit = read_gtt_limit_bytes();
        prio_cap = read_queue_priority_cap();
        global_cap = read_global_priority_cap();
    }
    if (!next_create) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }

    // Clone queue create infos so we can safely clamp queue priorities without mutating caller memory.
    VkDeviceCreateInfo mod_ci = *pCreateInfo;
    VkDeviceQueueCreateInfo *mod_queues = NULL;
    float **mod_prios = NULL;

    if (pCreateInfo->queueCreateInfoCount > 0 && pCreateInfo->pQueueCreateInfos != NULL) {
        mod_queues = (VkDeviceQueueCreateInfo *)calloc(pCreateInfo->queueCreateInfoCount, sizeof(VkDeviceQueueCreateInfo));
        mod_prios = (float **)calloc(pCreateInfo->queueCreateInfoCount, sizeof(float *));
        if (mod_queues && mod_prios) {
            for (uint32_t i = 0; i < pCreateInfo->queueCreateInfoCount; i++) {
                mod_queues[i] = pCreateInfo->pQueueCreateInfos[i];
                uint32_t qc = mod_queues[i].queueCount;
                if (qc > 0 && mod_queues[i].pQueuePriorities != NULL) {
                    mod_prios[i] = (float *)calloc(qc, sizeof(float));
                    if (mod_prios[i]) {
                        for (uint32_t q = 0; q < qc; q++) {
                            float p = mod_queues[i].pQueuePriorities[q];
                            if (p > prio_cap) {
                                p = prio_cap;
                            }
                            mod_prios[i][q] = p;
                        }
                        mod_queues[i].pQueuePriorities = mod_prios[i];
                    }
                }
                // Clamp VK_KHR_global_priority if chained on queue create info.
                VkBaseOutStructure *qnext = (VkBaseOutStructure *)mod_queues[i].pNext;
                while (qnext) {
                    if (qnext->sType == VK_STRUCTURE_TYPE_DEVICE_QUEUE_GLOBAL_PRIORITY_CREATE_INFO_KHR) {
                        VkDeviceQueueGlobalPriorityCreateInfoKHR *gp =
                            (VkDeviceQueueGlobalPriorityCreateInfoKHR *)qnext;
                        if (gp->globalPriority > global_cap) {
                            gp->globalPriority = global_cap;
                        }
                    }
                    qnext = qnext->pNext;
                }
            }
            mod_ci.pQueueCreateInfos = mod_queues;
        }
    }

    VkResult res = next_create(physicalDevice, &mod_ci, pAllocator, pDevice);

    if (mod_prios) {
        for (uint32_t i = 0; i < pCreateInfo->queueCreateInfoCount; i++) {
            free(mod_prios[i]);
        }
        free(mod_prios);
    }
    free(mod_queues);

    if (res != VK_SUCCESS) {
        return res;
    }

    pthread_mutex_lock(&g_lock);
    device_entry_t *dev = alloc_device_locked(dispatch_key(*pDevice));
    if (dev) {
        dev->device = *pDevice;
        dev->get_device_proc_addr = next_gdpa;
        dev->destroy_device = (PFN_vkDestroyDevice)next_gdpa(*pDevice, "vkDestroyDevice");
        dev->allocate_memory = (PFN_vkAllocateMemory)next_gdpa(*pDevice, "vkAllocateMemory");
        dev->free_memory = (PFN_vkFreeMemory)next_gdpa(*pDevice, "vkFreeMemory");
        dev->gtt_limit_bytes = gtt_limit;
    }
    pthread_mutex_unlock(&g_lock);

    return VK_SUCCESS;
}

static VKAPI_ATTR void VKAPI_CALL dra_DestroyDevice(
    VkDevice device,
    const VkAllocationCallbacks *pAllocator
) {
    if (device == VK_NULL_HANDLE) {
        return;
    }
    PFN_vkDestroyDevice next_destroy = NULL;
    pthread_mutex_lock(&g_lock);
    device_entry_t *dev = find_device_locked(dispatch_key(device));
    if (dev) {
        next_destroy = dev->destroy_device;
        free_device_alloc_table(dev);
        memset(dev, 0, sizeof(*dev));
    }
    pthread_mutex_unlock(&g_lock);

    if (next_destroy) {
        next_destroy(device, pAllocator);
    }
}

static bool is_host_pointer_import(const VkMemoryAllocateInfo *ai) {
    const VkBaseInStructure *cur = (const VkBaseInStructure *)ai->pNext;
    while (cur) {
        if (cur->sType == VK_STRUCTURE_TYPE_IMPORT_MEMORY_HOST_POINTER_INFO_EXT) {
            return true;
        }
        cur = cur->pNext;
    }
    return false;
}

static VKAPI_ATTR VkResult VKAPI_CALL dra_AllocateMemory(
    VkDevice device,
    const VkMemoryAllocateInfo *pAllocateInfo,
    const VkAllocationCallbacks *pAllocator,
    VkDeviceMemory *pMemory
) {
    if (!pAllocateInfo || !pMemory) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }

    uint64_t req_size = (uint64_t)pAllocateInfo->allocationSize;
    PFN_vkAllocateMemory next_alloc = NULL;
    uint64_t gtt_limit = 0;

    pthread_mutex_lock(&g_lock);
    device_entry_t *dev = find_device_locked(dispatch_key(device));
    if (!dev || !dev->allocate_memory) {
        pthread_mutex_unlock(&g_lock);
        return VK_ERROR_INITIALIZATION_FAILED;
    }
    next_alloc = dev->allocate_memory;
    gtt_limit = dev->gtt_limit_bytes;
    pthread_mutex_unlock(&g_lock);

    // Zero-copy host-pointer imports (VK_EXT_external_memory_host / amdgpu userptr) map
    // host RAM already accounted for by the container memory cgroup rather than TTM GTT.
    if (is_host_pointer_import(pAllocateInfo)) {
        return next_alloc(device, pAllocateInfo, pAllocator, pMemory);
    }

    // Lock-free atomic quota reservation before calling downstream ICD.
    uint64_t cur = 0;
    if (!atomic_try_reserve(req_size, gtt_limit, &cur)) {
        fprintf(stderr,
                "[amd-apu-dra-vk] GTT quota exceeded: requested=%llu B allocated=%llu B limit=%llu B\n",
                (unsigned long long)req_size,
                (unsigned long long)cur,
                (unsigned long long)gtt_limit);
        return VK_ERROR_OUT_OF_DEVICE_MEMORY;
    }
    atomic_fetch_add_explicit(&dev->allocated_bytes, req_size, memory_order_relaxed);

    VkResult res = next_alloc(device, pAllocateInfo, pAllocator, pMemory);
    if (res != VK_SUCCESS) {
        atomic_release_bytes(&dev->allocated_bytes, req_size);
        atomic_release_bytes(&g_total_allocated_bytes, req_size);
        return res;
    }

    alloc_node_t *node = (alloc_node_t *)malloc(sizeof(alloc_node_t));
    if (node) {
        size_t b = mem_bucket(*pMemory);
        node->memory = *pMemory;
        node->size = req_size;
        pthread_mutex_lock(&dev->alloc_lock);
        node->next = dev->buckets[b];
        dev->buckets[b] = node;
        pthread_mutex_unlock(&dev->alloc_lock);
    }

    return VK_SUCCESS;
}

static VKAPI_ATTR void VKAPI_CALL dra_FreeMemory(
    VkDevice device,
    VkDeviceMemory memory,
    const VkAllocationCallbacks *pAllocator
) {
    if (device == VK_NULL_HANDLE) {
        return;
    }

    PFN_vkFreeMemory next_free = NULL;
    pthread_mutex_lock(&g_lock);
    device_entry_t *dev = find_device_locked(dispatch_key(device));
    if (dev) {
        next_free = dev->free_memory;
    }
    pthread_mutex_unlock(&g_lock);

    if (dev && memory != VK_NULL_HANDLE) {
        size_t b = mem_bucket(memory);
        uint64_t freed_size = 0;
        pthread_mutex_lock(&dev->alloc_lock);
        alloc_node_t **pp = &dev->buckets[b];
        while (*pp) {
            if ((*pp)->memory == memory) {
                alloc_node_t *victim = *pp;
                *pp = victim->next;
                freed_size = (uint64_t)victim->size;
                free(victim);
                break;
            }
            pp = &(*pp)->next;
        }
        pthread_mutex_unlock(&dev->alloc_lock);
        if (freed_size > 0) {
            atomic_release_bytes(&dev->allocated_bytes, freed_size);
            atomic_release_bytes(&g_total_allocated_bytes, freed_size);
        }
    }

    if (next_free) {
        next_free(device, memory, pAllocator);
    }
}

static VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL amd_apu_dra_GetDeviceProcAddr_impl(VkDevice device, const char *pName);

__attribute__((visibility("default")))
VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL amd_apu_dra_GetDeviceProcAddr(VkDevice device, const char *pName) {
    return amd_apu_dra_GetDeviceProcAddr_impl(device, pName);
}

static VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL amd_apu_dra_GetDeviceProcAddr_impl(VkDevice device, const char *pName) {
    if (!pName) {
        return NULL;
    }
    if (strcmp(pName, "vkGetDeviceProcAddr") == 0) {
        return (PFN_vkVoidFunction)amd_apu_dra_GetDeviceProcAddr;
    }
    if (strcmp(pName, "vkDestroyDevice") == 0) {
        return (PFN_vkVoidFunction)dra_DestroyDevice;
    }
    if (strcmp(pName, "vkAllocateMemory") == 0) {
        return (PFN_vkVoidFunction)dra_AllocateMemory;
    }
    if (strcmp(pName, "vkFreeMemory") == 0) {
        return (PFN_vkVoidFunction)dra_FreeMemory;
    }

    if (device == VK_NULL_HANDLE) {
        return NULL;
    }
    PFN_vkGetDeviceProcAddr next_gdpa = NULL;
    pthread_mutex_lock(&g_lock);
    device_entry_t *dev = find_device_locked(dispatch_key(device));
    if (dev) {
        next_gdpa = dev->get_device_proc_addr;
    }
    pthread_mutex_unlock(&g_lock);

    if (next_gdpa) {
        return next_gdpa(device, pName);
    }
    return NULL;
}

__attribute__((visibility("default")))
VKAPI_ATTR PFN_vkVoidFunction VKAPI_CALL amd_apu_dra_GetInstanceProcAddr(VkInstance instance, const char *pName) {
    if (!pName) {
        return NULL;
    }
    if (strcmp(pName, "vkGetInstanceProcAddr") == 0) {
        return (PFN_vkVoidFunction)amd_apu_dra_GetInstanceProcAddr;
    }
    if (strcmp(pName, "vkCreateInstance") == 0) {
        return (PFN_vkVoidFunction)dra_CreateInstance;
    }
    if (strcmp(pName, "vkDestroyInstance") == 0) {
        return (PFN_vkVoidFunction)dra_DestroyInstance;
    }
    if (strcmp(pName, "vkGetPhysicalDeviceMemoryProperties") == 0) {
        return (PFN_vkVoidFunction)dra_GetPhysicalDeviceMemoryProperties;
    }
    if (strcmp(pName, "vkGetPhysicalDeviceMemoryProperties2") == 0 ||
        strcmp(pName, "vkGetPhysicalDeviceMemoryProperties2KHR") == 0) {
        return (PFN_vkVoidFunction)dra_GetPhysicalDeviceMemoryProperties2;
    }
    if (strcmp(pName, "vkCreateDevice") == 0) {
        return (PFN_vkVoidFunction)dra_CreateDevice;
    }
    if (strcmp(pName, "vkGetDeviceProcAddr") == 0) {
        return (PFN_vkVoidFunction)amd_apu_dra_GetDeviceProcAddr;
    }
    if (strcmp(pName, "vkDestroyDevice") == 0) {
        return (PFN_vkVoidFunction)dra_DestroyDevice;
    }
    if (strcmp(pName, "vkAllocateMemory") == 0) {
        return (PFN_vkVoidFunction)dra_AllocateMemory;
    }
    if (strcmp(pName, "vkFreeMemory") == 0) {
        return (PFN_vkVoidFunction)dra_FreeMemory;
    }

    if (instance == VK_NULL_HANDLE) {
        return NULL;
    }
    PFN_vkGetInstanceProcAddr next_gipa = NULL;
    pthread_mutex_lock(&g_lock);
    instance_entry_t *inst = find_instance_locked(dispatch_key(instance));
    if (inst) {
        next_gipa = inst->get_instance_proc_addr;
    }
    pthread_mutex_unlock(&g_lock);

    if (next_gipa) {
        return next_gipa(instance, pName);
    }
    return NULL;
}

__attribute__((visibility("default")))
VKAPI_ATTR VkResult VKAPI_CALL vkNegotiateLoaderLayerInterfaceVersion(VkNegotiateLayerInterface *pVersionStruct) {
    if (!pVersionStruct || pVersionStruct->sType != LAYER_NEGOTIATE_INTERFACE_STRUCT) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }
    if (pVersionStruct->loaderLayerInterfaceVersion >= 2) {
        pVersionStruct->loaderLayerInterfaceVersion = 2;
        pVersionStruct->pfnGetInstanceProcAddr = amd_apu_dra_GetInstanceProcAddr;
        pVersionStruct->pfnGetDeviceProcAddr = amd_apu_dra_GetDeviceProcAddr;
        pVersionStruct->pfnGetPhysicalDeviceProcAddr = NULL;
    }
    return VK_SUCCESS;
}
