"""Bound the native fixture run and its teardown."""
from contextlib import contextmanager
from contextvars import ContextVar
import signal
import sys
import time

SECOND = 1_000_000_000
HANG_SECONDS = 180
CLEANUP_SECONDS = 120
ACTIVE = ContextVar("native_fixture_clock", default=None)


class ClockExpired(RuntimeError):
    pass


class Clock:
    def __init__(self, hang_seconds=HANG_SECONDS):
        self.now = time.monotonic_ns
        self.deadline_ns = self.now() + hang_seconds * SECOND
        self.cleanup_deadline_ns = None
        self.watchdog = False
        self.previous_handler = None

    def effective_deadline(self):
        return self.cleanup_deadline_ns if self.cleanup_deadline_ns is not None else self.deadline_ns

    def remaining(self, maximum=None):
        self.check()
        seconds = (self.effective_deadline() - self.now()) / SECOND
        return seconds if maximum is None else min(maximum, seconds)

    def check(self, now=None):
        if (self.now() if now is None else now) >= self.effective_deadline():
            error = ClockExpired("native fixture deadline expired")
            self.fail()
            raise error

    def fail(self):
        if self.cleanup_deadline_ns is None:
            self.cleanup_deadline_ns = self.now() + CLEANUP_SECONDS * SECOND
        self.disarm()
        self.arm_cleanup()

    def arm_cleanup(self):
        if self.watchdog and self.cleanup_deadline_ns is not None:
            remaining = (self.cleanup_deadline_ns - self.now()) / SECOND
            if remaining > 0:
                signal.setitimer(signal.ITIMER_REAL, remaining)

    def begin_cleanup(self, *, final=False):
        error = sys.exc_info()[1]
        if error is None and self.now() >= self.effective_deadline():
            error = ClockExpired("fixture work deadline ended before cleanup")
        if error is not None:
            self.fail()
        if final and self.cleanup_deadline_ns is None:
            self.cleanup_deadline_ns = self.now() + CLEANUP_SECONDS * SECOND
        self.arm_cleanup()

    def arm(self):
        if self.watchdog and self.cleanup_deadline_ns is None:
            signal.setitimer(signal.ITIMER_REAL, max(0.000001, (self.effective_deadline() - self.now()) / SECOND))

    def disarm(self):
        if self.watchdog:
            signal.setitimer(signal.ITIMER_REAL, 0)

    def alarm(self, _number, _frame):
        self.check()
        self.arm()

    @contextmanager
    def activate(self, watchdog=False):
        token = ACTIVE.set(self)
        self.watchdog = watchdog
        if watchdog:
            self.previous_handler = signal.signal(signal.SIGALRM, self.alarm)
        try:
            self.arm()
            yield self
        finally:
            self.disarm()
            self.restore(token)

    def restore(self, token):
        if self.watchdog:
            signal.signal(signal.SIGALRM, self.previous_handler)
        ACTIVE.reset(token)


def timeout(maximum=HANG_SECONDS):
    clock = ACTIVE.get()
    return maximum if clock is None else clock.remaining(maximum)


def parent_deadline(maximum=HANG_SECONDS):
    return time.monotonic_ns() + int(timeout(maximum) * SECOND)


def remaining_until(deadline_ns, maximum):
    remaining_ns = deadline_ns - time.monotonic_ns()
    if remaining_ns <= 0:
        raise ClockExpired("native fixture operation deadline expired")
    return min(maximum, remaining_ns / SECOND)


def failure():
    clock = ACTIVE.get()
    if clock is not None:
        clock.fail()
