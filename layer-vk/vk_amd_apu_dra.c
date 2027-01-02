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
    uint64_t vram_limit_bytes;
    float queue_priority_cap;
    VkQueueGlobalPriorityKHR global_priority_cap;
} instance_entry_t;

typedef struct alloc_node {
    VkDeviceMemory memory;
    VkDeviceSize size;
    bool charged_vram;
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
    uint64_t vram_limit_bytes;
    _Atomic uint64_t allocated_bytes;
    _Atomic uint64_t vram_allocated_bytes;
    _Atomic uint32_t vram_spill_logged;
    uint32_t mem_type_count;
    bool is_device_local[VK_MAX_MEMORY_TYPES];
    int32_t gtt_fallback_mt[VK_MAX_MEMORY_TYPES];
    pthread_mutex_t alloc_lock;
    bool alloc_lock_init;
    alloc_node_t *buckets[ALLOC_TABLE_BUCKETS];
} device_entry_t;

static pthread_mutex_t g_lock = PTHREAD_MUTEX_INITIALIZER;
static instance_entry_t g_instances[MAX_INSTANCES];
static device_entry_t g_devices[MAX_DEVICES];
static _Atomic uint64_t g_total_allocated_bytes = 0;
static _Atomic uint64_t g_total_vram_allocated_bytes = 0;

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

static uint64_t read_vram_limit_bytes(void) {
    return read_env_u64("AMD_APU_DRA_VRAM_LIMIT_BYTES");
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
            atomic_store_explicit(&g_devices[i].vram_allocated_bytes, 0, memory_order_relaxed);
            atomic_store_explicit(&g_devices[i].vram_spill_logged, 0, memory_order_relaxed);
            for (uint32_t m = 0; m < VK_MAX_MEMORY_TYPES; m++) {
                g_devices[i].gtt_fallback_mt[m] = -1;
            }
            return &g_devices[i];
        }
    }
    return NULL;
}

static bool atomic_try_reserve_counter(_Atomic uint64_t *counter, uint64_t req_size, uint64_t limit, uint64_t *observed_cur) {
    uint64_t cur = atomic_load_explicit(counter, memory_order_relaxed);
    for (;;) {
        if (limit > 0 && (req_size > limit || cur > limit - req_size)) {
            if (observed_cur) {
                *observed_cur = cur;
            }
            return false;
        }
        uint64_t next = cur + req_size;
        if (atomic_compare_exchange_weak_explicit(
                counter, &cur, next, memory_order_acq_rel, memory_order_relaxed)) {
            return true;
        }
    }
}

static bool atomic_try_reserve(uint64_t req_size, uint64_t gtt_limit, uint64_t *observed_cur) {
    return atomic_try_reserve_counter(&g_total_allocated_bytes, req_size, gtt_limit, observed_cur);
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

static int count_bits_u32(uint32_t x) {
    int c = 0;
    while (x) {
        c += (int)(x & 1u);
        x >>= 1;
    }
    return c;
}

/*
 * Builds per-memory-type VRAM classification and pure-GTT spillover targets.
 * On unified-memory AMD APUs (RADV Raven/Picasso/Renoir), DEVICE_LOCAL memory types
 * map to AMDGPU_GEM_DOMAIN_VRAM | AMDGPU_GEM_DOMAIN_GTT and greedily fill the small
 * carved-out VRAM (e.g. 256 MiB) first, which can starve amdgpu VM page tables
 * (BO_VA -12 / -ENOMEM). Spilling over-quota DEVICE_LOCAL allocations to a matching
 * non-DEVICE_LOCAL (pure AMDGPU_GEM_DOMAIN_GTT) type preserves bandwidth and keeps
 * per-pod VRAM strictly within AMD_APU_DRA_VRAM_LIMIT_BYTES.
 */
static void init_device_mem_map(device_entry_t *dev, const VkPhysicalDeviceMemoryProperties *props) {
    if (!dev || !props) {
        return;
    }
    uint32_t count = props->memoryTypeCount;
    if (count > VK_MAX_MEMORY_TYPES) {
        count = VK_MAX_MEMORY_TYPES;
    }
    dev->mem_type_count = count;

    for (uint32_t i = 0; i < count; i++) {
        VkMemoryPropertyFlags flags = props->memoryTypes[i].propertyFlags;
        uint32_t heap = props->memoryTypes[i].heapIndex;
        VkMemoryHeapFlags hflags = (heap < props->memoryHeapCount) ? props->memoryHeaps[heap].flags : 0;
        dev->is_device_local[i] =
            ((flags & VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT) != 0) ||
            ((hflags & VK_MEMORY_HEAP_DEVICE_LOCAL_BIT) != 0);
        dev->gtt_fallback_mt[i] = -1;
    }

    for (uint32_t i = 0; i < count; i++) {
        if (!dev->is_device_local[i]) {
            continue;
        }
        VkMemoryPropertyFlags src_flags = props->memoryTypes[i].propertyFlags;
        VkMemoryPropertyFlags req_non_local = src_flags & ~VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT;
        bool want_uncached = (src_flags & VK_MEMORY_PROPERTY_HOST_CACHED_BIT) == 0;

        int32_t best = -1;
        int best_extra = 999;

        for (int pass = 0; pass < 2 && best < 0; pass++) {
            for (uint32_t j = 0; j < count; j++) {
                if (dev->is_device_local[j]) {
                    continue;
                }
                VkMemoryPropertyFlags j_flags = props->memoryTypes[j].propertyFlags;
                if ((j_flags & req_non_local) != req_non_local) {
                    continue;
                }
                if (pass == 0 && want_uncached && (j_flags & VK_MEMORY_PROPERTY_HOST_CACHED_BIT)) {
                    continue;
                }
                /* Prefer minimal extra flags beyond HOST_VISIBLE|HOST_COHERENT (avoid DEVICE_UNCACHED unless requested). */
                VkMemoryPropertyFlags extra = j_flags & ~(req_non_local | VK_MEMORY_PROPERTY_HOST_VISIBLE_BIT | VK_MEMORY_PROPERTY_HOST_COHERENT_BIT);
                int score = count_bits_u32((uint32_t)extra);
                if (best < 0 || score < best_extra) {
                    best = (int32_t)j;
                    best_extra = score;
                }
            }
        }
        dev->gtt_fallback_mt[i] = best;
    }
}

static bool is_host_pointer_import(const VkMemoryAllocateInfo *info) {
    const VkBaseInStructure *cur = (const VkBaseInStructure *)info->pNext;
    while (cur) {
        if (cur->sType == VK_STRUCTURE_TYPE_IMPORT_MEMORY_HOST_POINTER_INFO_EXT) {
            return true;
        }
        cur = cur->pNext;
    }
    return false;
}

static bool is_dedicated_image_alloc(const VkMemoryAllocateInfo *info) {
    const VkBaseInStructure *cur = (const VkBaseInStructure *)info->pNext;
    while (cur) {
        if (cur->sType == VK_STRUCTURE_TYPE_MEMORY_DEDICATED_ALLOCATE_INFO) {
            const VkMemoryDedicatedAllocateInfo *ded = (const VkMemoryDedicatedAllocateInfo *)cur;
            if (ded->image != VK_NULL_HANDLE) {
                return true;
            }
        }
        cur = cur->pNext;
    }
    return false;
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
    uint64_t dev_vram = atomic_exchange_explicit(&dev->vram_allocated_bytes, 0, memory_order_acq_rel);
    atomic_release_bytes(&g_total_vram_allocated_bytes, dev_vram);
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
    uint64_t vram_limit = read_vram_limit_bytes();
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
        entry->vram_limit_bytes = vram_limit;
        entry->queue_priority_cap = queue_cap;
        entry->global_priority_cap = global_cap;
    }
    pthread_mutex_unlock(&g_lock);

    if (gtt_limit > 0 || vram_limit > 0) {
        fprintf(stderr, "[amd-apu-dra-vk] active: gtt_limit=%llu MiB vram_limit=%llu MiB queue_cap=%.2f\n",
                (unsigned long long)(gtt_limit / (1024ULL * 1024ULL)),
                (unsigned long long)(vram_limit / (1024ULL * 1024ULL)),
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
    PFN_vkGetPhysicalDeviceMemoryProperties next_mem_props = NULL;
    uint64_t gtt_limit = 0;
    uint64_t vram_limit = 0;
    float prio_cap = 1.0f;
    VkQueueGlobalPriorityKHR global_cap = VK_QUEUE_GLOBAL_PRIORITY_HIGH_KHR;
    bool have_inst_cfg = false;

    pthread_mutex_lock(&g_lock);
    instance_entry_t *inst = find_instance_locked(dispatch_key(physicalDevice));
    if (inst) {
        if (!next_create) {
            next_create = inst->create_device;
        }
        next_mem_props = inst->get_mem_props;
        gtt_limit = inst->gtt_limit_bytes;
        vram_limit = inst->vram_limit_bytes;
        prio_cap = inst->queue_priority_cap;
        global_cap = inst->global_priority_cap;
        have_inst_cfg = true;
    }
    pthread_mutex_unlock(&g_lock);

    if (!have_inst_cfg) {
        gtt_limit = read_gtt_limit_bytes();
        vram_limit = read_vram_limit_bytes();
        prio_cap = read_queue_priority_cap();
        global_cap = read_global_priority_cap();
    }
    if (!next_mem_props) {
        next_mem_props = (PFN_vkGetPhysicalDeviceMemoryProperties)next_gipa(VK_NULL_HANDLE, "vkGetPhysicalDeviceMemoryProperties");
    }
    if (!next_create) {
        return VK_ERROR_INITIALIZATION_FAILED;
    }

    VkPhysicalDeviceMemoryProperties raw_mem_props;
    bool have_mem_props = false;
    memset(&raw_mem_props, 0, sizeof(raw_mem_props));
    if (next_mem_props) {
        next_mem_props(physicalDevice, &raw_mem_props);
        have_mem_props = (raw_mem_props.memoryTypeCount > 0);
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
        dev->vram_limit_bytes = vram_limit;
        if (have_mem_props) {
            init_device_mem_map(dev, &raw_mem_props);
        }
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
    uint64_t vram_limit = 0;
    bool is_dev_local = false;
    int32_t fallback_mt = -1;

    pthread_mutex_lock(&g_lock);
    device_entry_t *dev = find_device_locked(dispatch_key(device));
    if (!dev || !dev->allocate_memory) {
        pthread_mutex_unlock(&g_lock);
        return VK_ERROR_INITIALIZATION_FAILED;
    }
    next_alloc = dev->allocate_memory;
    gtt_limit = dev->gtt_limit_bytes;
    vram_limit = dev->vram_limit_bytes;
    if (pAllocateInfo->memoryTypeIndex < dev->mem_type_count) {
        is_dev_local = dev->is_device_local[pAllocateInfo->memoryTypeIndex];
        fallback_mt = dev->gtt_fallback_mt[pAllocateInfo->memoryTypeIndex];
    }
    pthread_mutex_unlock(&g_lock);

    // Charge all Vulkan memory allocations, including VK_EXT_external_memory_host
    // (amdgpu userptr), against the pod GTT quota. On Linux amdgpu, userptr BOs
    // count against kernel GTT (drm-memory-gtt / mem_info_gtt_used) and pin host RAM.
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

    // Enforce per-pod VRAM quota on DEVICE_LOCAL allocations (which on RADV APUs
    // use AMDGPU_GEM_DOMAIN_VRAM | GTT and can otherwise fill the 256 MiB VRAM
    // carve-out and starve amdgpu GPU VM page tables). When a pod's VRAM quota is
    // exhausted, transparently spill eligible buffer allocations to a matching
    // pure-GTT memory type; otherwise reject with VK_ERROR_OUT_OF_DEVICE_MEMORY.
    VkMemoryAllocateInfo local_ai = *pAllocateInfo;
    const VkMemoryAllocateInfo *effective_ai = pAllocateInfo;
    bool charged_vram = false;
    if (vram_limit > 0 && is_dev_local && !is_host_pointer_import(pAllocateInfo)) {
        uint64_t vram_cur = 0;
        if (atomic_try_reserve_counter(&g_total_vram_allocated_bytes, req_size, vram_limit, &vram_cur)) {
            atomic_fetch_add_explicit(&dev->vram_allocated_bytes, req_size, memory_order_relaxed);
            charged_vram = true;
        } else if (!is_dedicated_image_alloc(pAllocateInfo) && fallback_mt >= 0) {
            local_ai.memoryTypeIndex = (uint32_t)fallback_mt;
            effective_ai = &local_ai;
            if (atomic_fetch_add_explicit(&dev->vram_spill_logged, 1, memory_order_relaxed) == 0) {
                fprintf(stderr,
                        "[amd-apu-dra-vk] VRAM quota (%llu MiB) reached; spilling DEVICE_LOCAL mt=%u -> pure-GTT mt=%d (first spill=%llu MiB)\n",
                        (unsigned long long)(vram_limit / (1024ULL * 1024ULL)),
                        pAllocateInfo->memoryTypeIndex,
                        fallback_mt,
                        (unsigned long long)(req_size / (1024ULL * 1024ULL)));
            }
        } else {
            fprintf(stderr,
                    "[amd-apu-dra-vk] VRAM quota exceeded: requested=%llu B allocated=%llu B limit=%llu B\n",
                    (unsigned long long)req_size,
                    (unsigned long long)vram_cur,
                    (unsigned long long)vram_limit);
            atomic_release_bytes(&dev->allocated_bytes, req_size);
            atomic_release_bytes(&g_total_allocated_bytes, req_size);
            return VK_ERROR_OUT_OF_DEVICE_MEMORY;
        }
    }

    VkResult res = next_alloc(device, effective_ai, pAllocator, pMemory);
    if (res != VK_SUCCESS) {
        atomic_release_bytes(&dev->allocated_bytes, req_size);
        atomic_release_bytes(&g_total_allocated_bytes, req_size);
        if (charged_vram) {
            atomic_release_bytes(&dev->vram_allocated_bytes, req_size);
            atomic_release_bytes(&g_total_vram_allocated_bytes, req_size);
        }
        return res;
    }

    alloc_node_t *node = (alloc_node_t *)malloc(sizeof(alloc_node_t));
    if (node) {
        size_t b = mem_bucket(*pMemory);
        node->memory = *pMemory;
        node->size = req_size;
        node->charged_vram = charged_vram;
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
        bool freed_vram = false;
        pthread_mutex_lock(&dev->alloc_lock);
        alloc_node_t **pp = &dev->buckets[b];
        while (*pp) {
            if ((*pp)->memory == memory) {
                alloc_node_t *victim = *pp;
                *pp = victim->next;
                freed_size = (uint64_t)victim->size;
                freed_vram = victim->charged_vram;
                free(victim);
                break;
            }
            pp = &(*pp)->next;
        }
        pthread_mutex_unlock(&dev->alloc_lock);
        if (freed_size > 0) {
            atomic_release_bytes(&dev->allocated_bytes, freed_size);
            atomic_release_bytes(&g_total_allocated_bytes, freed_size);
            if (freed_vram) {
                atomic_release_bytes(&dev->vram_allocated_bytes, freed_size);
                atomic_release_bytes(&g_total_vram_allocated_bytes, freed_size);
            }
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
