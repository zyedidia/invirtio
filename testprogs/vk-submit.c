// SPDX-License-Identifier: GPL-2.0
/*
 * Time the round trip of one small submission, with Vulkan on the device of
 * a DRM render node. Each submission fills 4 bytes of a buffer, so that the
 * kernel runs a real command buffer, and the program waits for its fence
 * before the next one. The first WARMUP submissions are not timed. The
 * program prints the mean, median and 99th percentile of the rest in
 * microseconds.
 *
 * usage: vk-submit <render node> [submissions]
 */
#include <time.h>

#include "vkutil.h"

#define WARMUP 200

static double now_us(void)
{
	struct timespec ts;

	clock_gettime(CLOCK_MONOTONIC, &ts);
	return ts.tv_sec * 1e6 + ts.tv_nsec / 1e3;
}

static int compare(const void *a, const void *b)
{
	double x = *(const double *)a, y = *(const double *)b;

	return (x > y) - (x < y);
}

int main(int argc, char **argv)
{
	VkMemoryRequirements req;
	VkDeviceMemory mem;
	VkCommandBuffer cmd;
	VkFence fence;
	struct gpu g;
	VkBuffer b;
	double *lat, sum = 0, t;
	long n = 20000, i;

	setvbuf(stdout, NULL, _IOLBF, 0);
	prog = "vk-submit";
	role = "main";
	if (argc == 3)
		n = strtol(argv[2], NULL, 10);
	if ((argc != 2 && argc != 3) || n < 1) {
		fprintf(stderr, "usage: vk-submit <render node> [submissions]\n");
		return 2;
	}
	gpu_init(&g, argv[1], NULL, 0);

	VkBufferCreateInfo bci = {
		.sType = VK_STRUCTURE_TYPE_BUFFER_CREATE_INFO,
		.size = 4096,
		.usage = VK_BUFFER_USAGE_TRANSFER_DST_BIT,
	};
	check(vkCreateBuffer(g.dev, &bci, NULL, &b), "vkCreateBuffer");
	vkGetBufferMemoryRequirements(g.dev, b, &req);
	VkMemoryAllocateInfo mai = {
		.sType = VK_STRUCTURE_TYPE_MEMORY_ALLOCATE_INFO,
		.allocationSize = req.size,
		.memoryTypeIndex = memory_type(&g, req.memoryTypeBits,
					       VK_MEMORY_PROPERTY_DEVICE_LOCAL_BIT, 0),
	};
	check(vkAllocateMemory(g.dev, &mai, NULL, &mem), "vkAllocateMemory");
	check(vkBindBufferMemory(g.dev, b, mem, 0), "vkBindBufferMemory");

	VkCommandBufferAllocateInfo cai = {
		.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_ALLOCATE_INFO,
		.commandPool = g.pool,
		.level = VK_COMMAND_BUFFER_LEVEL_PRIMARY,
		.commandBufferCount = 1,
	};
	VkCommandBufferBeginInfo begin = {
		.sType = VK_STRUCTURE_TYPE_COMMAND_BUFFER_BEGIN_INFO,
	};
	check(vkAllocateCommandBuffers(g.dev, &cai, &cmd),
	      "vkAllocateCommandBuffers");
	check(vkBeginCommandBuffer(cmd, &begin), "vkBeginCommandBuffer");
	vkCmdFillBuffer(cmd, b, 0, 4, 0x5a5a5a5a);
	check(vkEndCommandBuffer(cmd), "vkEndCommandBuffer");

	VkFenceCreateInfo fci = { .sType = VK_STRUCTURE_TYPE_FENCE_CREATE_INFO };
	VkSubmitInfo si = {
		.sType = VK_STRUCTURE_TYPE_SUBMIT_INFO,
		.commandBufferCount = 1,
		.pCommandBuffers = &cmd,
	};
	check(vkCreateFence(g.dev, &fci, NULL, &fence), "vkCreateFence");
	lat = malloc(n * sizeof(*lat));
	if (!lat)
		die("allocating the latencies", VK_ERROR_OUT_OF_HOST_MEMORY);
	for (i = -WARMUP; i < n; i++) {
		t = now_us();
		check(vkQueueSubmit(g.queue, 1, &si, fence), "vkQueueSubmit");
		check(vkWaitForFences(g.dev, 1, &fence, VK_TRUE,
				      10ull * 1000000000),
		      "vkWaitForFences");
		t = now_us() - t;
		check(vkResetFences(g.dev, 1, &fence), "vkResetFences");
		if (i >= 0) {
			lat[i] = t;
			sum += t;
		}
	}
	qsort(lat, n, sizeof(*lat), compare);
	printf("vk-submit: main: %ld submissions, mean %.2f us, p50 %.2f us, p99 %.2f us\n",
	       n, sum / n, lat[n / 2], lat[(long)(n * 0.99)]);

	free(lat);
	vkDestroyFence(g.dev, fence, NULL);
	vkFreeCommandBuffers(g.dev, g.pool, 1, &cmd);
	vkDestroyBuffer(g.dev, b, NULL);
	vkFreeMemory(g.dev, mem, NULL);
	gpu_destroy(&g);
	return 0;
}
