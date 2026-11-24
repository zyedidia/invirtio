// SPDX-License-Identifier: GPL-2.0
/*
 * The init of the input-test guest, which exercises the virtio-input backend
 * without a USB controller. It creates four uinput devices, which the
 * backend exports with vduse_input.match=all: a keyboard with LEDs and
 * repeat, a relative mouse with a wheel, a touchscreen with ten multitouch
 * slots and INPUT_PROP_DIRECT, and a gamepad with two absolute sticks.
 *
 * The host drives the test through the keyboard's LEDs, which reach this
 * program as EV_LED events. Turning LED_MISC on makes every device play its
 * script, after which the keyboard presses and releases KEY_F23 to mark the
 * end. Turning LED_SUSPEND on removes every device and creates it again.
 * Each change of LED_KANA makes the keyboard answer at once with a press and
 * release of KEY_F24, for round-trip measurements. Each change of LED_CAPSL
 * is printed as "capslock <value>".
 *
 * LED_MISC and LED_SUSPEND also print a line on the console when they are
 * done.
 */
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include <linux/uinput.h>
#include <sys/ioctl.h>
#include <sys/mount.h>
#include <sys/stat.h>

enum { KBD, MOUSE, TOUCH, PAD, NR_DEVS };

static int fds[NR_DEVS] = { -1, -1, -1, -1 };

static void die(const char *fmt, ...)
{
	va_list ap;

	va_start(ap, fmt);
	fprintf(stderr, "input-guest-test: ");
	vfprintf(stderr, fmt, ap);
	fprintf(stderr, ": %s\n", strerror(errno));
	va_end(ap);
	/* PID 1 must not exit. */
	for (;;)
		pause();
}

static void xioctl(int fd, unsigned long req, unsigned long arg)
{
	if (ioctl(fd, req, arg) < 0)
		die("ioctl 0x%lx", req);
}

static void abs_setup(int fd, unsigned int code, int min, int max, int res)
{
	struct uinput_abs_setup a = {
		.code = code,
		.absinfo = { .minimum = min, .maximum = max, .resolution = res },
	};

	xioctl(fd, UI_SET_ABSBIT, code);
	if (ioctl(fd, UI_ABS_SETUP, &a) < 0)
		die("UI_ABS_SETUP");
}

static int create(int which)
{
	static const char *const names[NR_DEVS] = {
		"InvirtIO test keyboard", "InvirtIO test mouse",
		"InvirtIO test touchscreen", "InvirtIO test gamepad",
	};
	struct uinput_setup setup = {
		.id = { .bustype = BUS_USB, .vendor = 0x1d6b,
			.product = 0x0100 + which, .version = 1 },
	};
	unsigned int i;
	int fd;

	fd = open("/dev/uinput", O_RDWR | O_NONBLOCK | O_CLOEXEC);
	if (fd < 0)
		die("cannot open /dev/uinput");
	snprintf(setup.name, sizeof(setup.name), "%s", names[which]);

	switch (which) {
	case KBD:
		xioctl(fd, UI_SET_EVBIT, EV_KEY);
		for (i = KEY_ESC; i <= KEY_F24; i++)
			xioctl(fd, UI_SET_KEYBIT, i);
		xioctl(fd, UI_SET_EVBIT, EV_MSC);
		xioctl(fd, UI_SET_MSCBIT, MSC_SCAN);
		xioctl(fd, UI_SET_EVBIT, EV_LED);
		xioctl(fd, UI_SET_LEDBIT, LED_NUML);
		xioctl(fd, UI_SET_LEDBIT, LED_CAPSL);
		xioctl(fd, UI_SET_LEDBIT, LED_SCROLLL);
		xioctl(fd, UI_SET_LEDBIT, LED_KANA);
		xioctl(fd, UI_SET_LEDBIT, LED_SUSPEND);
		xioctl(fd, UI_SET_LEDBIT, LED_MISC);
		xioctl(fd, UI_SET_EVBIT, EV_REP);
		break;
	case MOUSE:
		xioctl(fd, UI_SET_EVBIT, EV_KEY);
		xioctl(fd, UI_SET_KEYBIT, BTN_LEFT);
		xioctl(fd, UI_SET_KEYBIT, BTN_RIGHT);
		xioctl(fd, UI_SET_KEYBIT, BTN_MIDDLE);
		xioctl(fd, UI_SET_EVBIT, EV_REL);
		xioctl(fd, UI_SET_RELBIT, REL_X);
		xioctl(fd, UI_SET_RELBIT, REL_Y);
		xioctl(fd, UI_SET_RELBIT, REL_WHEEL);
		break;
	case TOUCH:
		xioctl(fd, UI_SET_PROPBIT, INPUT_PROP_DIRECT);
		xioctl(fd, UI_SET_EVBIT, EV_KEY);
		xioctl(fd, UI_SET_KEYBIT, BTN_TOUCH);
		xioctl(fd, UI_SET_EVBIT, EV_ABS);
		abs_setup(fd, ABS_X, 0, 4095, 16);
		abs_setup(fd, ABS_Y, 0, 4095, 16);
		abs_setup(fd, ABS_MT_SLOT, 0, 9, 0);
		abs_setup(fd, ABS_MT_TRACKING_ID, 0, 65535, 0);
		abs_setup(fd, ABS_MT_POSITION_X, 0, 4095, 16);
		abs_setup(fd, ABS_MT_POSITION_Y, 0, 4095, 16);
		break;
	case PAD:
		xioctl(fd, UI_SET_EVBIT, EV_KEY);
		xioctl(fd, UI_SET_KEYBIT, BTN_SOUTH);
		xioctl(fd, UI_SET_KEYBIT, BTN_EAST);
		xioctl(fd, UI_SET_EVBIT, EV_ABS);
		abs_setup(fd, ABS_X, -32768, 32767, 0);
		abs_setup(fd, ABS_Y, -32768, 32767, 0);
		abs_setup(fd, ABS_RX, -32768, 32767, 0);
		abs_setup(fd, ABS_RY, -32768, 32767, 0);
		break;
	}

	if (ioctl(fd, UI_DEV_SETUP, &setup) < 0)
		die("UI_DEV_SETUP");
	xioctl(fd, UI_DEV_CREATE, 0);
	return fd;
}

static void emit(int fd, unsigned int type, unsigned int code, int value)
{
	struct input_event ev = { .type = type, .code = code, .value = value };

	if (write(fd, &ev, sizeof(ev)) != sizeof(ev))
		die("write");
}

static void syn(int fd)
{
	emit(fd, EV_SYN, SYN_REPORT, 0);
}

static void sleep_ms(long ms)
{
	struct timespec ts = { .tv_sec = ms / 1000,
			       .tv_nsec = (ms % 1000) * 1000000 };

	while (nanosleep(&ts, &ts) < 0 && errno == EINTR)
		;
}

static void key(int fd, unsigned int code)
{
	emit(fd, EV_MSC, MSC_SCAN, code);
	emit(fd, EV_KEY, code, 1);
	syn(fd);
	emit(fd, EV_MSC, MSC_SCAN, code);
	emit(fd, EV_KEY, code, 0);
	syn(fd);
}

/* The scripts, which the host's test checks event by event. */
static void play(void)
{
	static const unsigned int word[] = {
		KEY_I, KEY_N, KEY_V, KEY_I, KEY_R, KEY_T, KEY_I, KEY_O,
	};
	unsigned int i;

	for (i = 0; i < sizeof(word) / sizeof(word[0]); i++)
		key(fds[KBD], word[i]);

	for (i = 0; i < 4; i++) {
		emit(fds[MOUSE], EV_REL, i % 2 ? REL_Y : REL_X,
		     i < 2 ? 10 : -10);
		syn(fds[MOUSE]);
	}
	emit(fds[MOUSE], EV_REL, REL_WHEEL, 1);
	syn(fds[MOUSE]);
	emit(fds[MOUSE], EV_KEY, BTN_LEFT, 1);
	syn(fds[MOUSE]);
	emit(fds[MOUSE], EV_KEY, BTN_LEFT, 0);
	syn(fds[MOUSE]);

	/* Two fingers down, moving, then up. */
	for (i = 0; i < 2; i++) {
		emit(fds[TOUCH], EV_ABS, ABS_MT_SLOT, i);
		emit(fds[TOUCH], EV_ABS, ABS_MT_TRACKING_ID, 100 + i);
		emit(fds[TOUCH], EV_ABS, ABS_MT_POSITION_X, 1000 + 1000 * i);
		emit(fds[TOUCH], EV_ABS, ABS_MT_POSITION_Y, 1000);
	}
	emit(fds[TOUCH], EV_KEY, BTN_TOUCH, 1);
	emit(fds[TOUCH], EV_ABS, ABS_X, 1000);
	emit(fds[TOUCH], EV_ABS, ABS_Y, 1000);
	syn(fds[TOUCH]);
	for (i = 0; i < 2; i++) {
		emit(fds[TOUCH], EV_ABS, ABS_MT_SLOT, i);
		emit(fds[TOUCH], EV_ABS, ABS_MT_POSITION_Y, 2000);
	}
	emit(fds[TOUCH], EV_ABS, ABS_Y, 2000);
	syn(fds[TOUCH]);
	for (i = 0; i < 2; i++) {
		emit(fds[TOUCH], EV_ABS, ABS_MT_SLOT, i);
		emit(fds[TOUCH], EV_ABS, ABS_MT_TRACKING_ID, -1);
	}
	emit(fds[TOUCH], EV_KEY, BTN_TOUCH, 0);
	syn(fds[TOUCH]);

	emit(fds[PAD], EV_ABS, ABS_X, 32767);
	emit(fds[PAD], EV_ABS, ABS_RY, -32768);
	syn(fds[PAD]);
	emit(fds[PAD], EV_KEY, BTN_SOUTH, 1);
	syn(fds[PAD]);
	emit(fds[PAD], EV_KEY, BTN_SOUTH, 0);
	emit(fds[PAD], EV_ABS, ABS_X, 0);
	emit(fds[PAD], EV_ABS, ABS_RY, 0);
	syn(fds[PAD]);

	/* Let every device's frames go out before the end marker. */
	sleep_ms(100);
	key(fds[KBD], KEY_F23);
}

static void create_all(void)
{
	int i;

	for (i = 0; i < NR_DEVS; i++)
		fds[i] = create(i);
}

static void destroy_all(void)
{
	int i;

	for (i = 0; i < NR_DEVS; i++) {
		ioctl(fds[i], UI_DEV_DESTROY);
		close(fds[i]);
		fds[i] = -1;
	}
}

int main(void)
{
	struct input_event ev;
	struct pollfd p;

	setvbuf(stdout, NULL, _IOLBF, 0);
	mkdir("/dev", 0755);
	if (mount("devtmpfs", "/dev", "devtmpfs", 0, NULL) < 0 &&
	    errno != EBUSY)
		die("cannot mount /dev");

	create_all();
	printf("input-guest-test: ready\n");

	for (;;) {
		p = (struct pollfd){ .fd = fds[KBD], .events = POLLIN };
		if (poll(&p, 1, -1) < 0) {
			if (errno == EINTR)
				continue;
			die("poll");
		}
		while (read(fds[KBD], &ev, sizeof(ev)) == sizeof(ev)) {
			if (ev.type != EV_LED)
				continue;
			switch (ev.code) {
			case LED_KANA:
				key(fds[KBD], KEY_F24);
				break;
			case LED_MISC:
				if (ev.value) {
					play();
					printf("input-guest-test: played\n");
				}
				break;
			case LED_SUSPEND:
				if (ev.value) {
					destroy_all();
					create_all();
					printf("input-guest-test: recreated\n");
				}
				break;
			case LED_CAPSL:
				printf("capslock %d\n", ev.value);
				break;
			}
		}
	}
}
