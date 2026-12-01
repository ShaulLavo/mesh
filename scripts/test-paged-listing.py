#!/usr/bin/env python3
"""Offset-paged GitHub listings never skip or repeat an item, even when the list changes between pages."""
import contextlib
import importlib
import io
import json
import os
import unittest
import urllib.parse
from unittest import mock

from fixtures import paged_listing

drafts = importlib.import_module("list-release-drafts")


class PagedApi:
    """Serve items newest first by offset, like the GitHub list API, applying
    mutations[n](items) right after the n-th request has been answered, or
    mutations[(page, k)](items) right after page is requested for the k-th time."""

    def __init__(self, items, mutations=None):
        self.items, self.mutations, self.pages = items, mutations or {}, []

    def get(self, endpoint):
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(endpoint).query)
        size, page = int(query["per_page"][0]), int(query["page"][0])
        batch = json.loads(json.dumps(self.items[(page - 1) * size:page * size]))
        self.pages.append(page)
        for key in (len(self.pages), (page, self.pages.count(page))):
            if key in self.mutations:
                self.mutations[key](self.items)
        return batch

    def check_output(self, command, **_):
        return json.dumps(self.get(command[2])).encode()


def numbered(count, **fields):
    return [dict(id=number, **fields) for number in range(count, 0, -1)]


def delete_first(items):
    items.pop(0)


def insert_first(number):
    return lambda items: items.insert(0, {"id": number})


class StableReadTests(unittest.TestCase):
    def read(self, api, size=4, **options):
        return paged_listing.read_stable(
            lambda page: api.get(f"endpoint?per_page={size}&page={page}"), size, "endpoint", **options)

    def test_a_listing_that_fits_one_page_takes_one_request(self):
        api = PagedApi(numbered(3))
        self.assertEqual([item["id"] for item in self.read(api)], [3, 2, 1])
        self.assertEqual(api.pages, [1])

    def test_a_stable_multi_page_listing_is_read_twice(self):
        api = PagedApi(numbered(10))
        self.assertEqual([item["id"] for item in self.read(api)], list(range(10, 0, -1)))
        self.assertEqual(api.pages, [1, 2, 3, 1, 2, 3])

    def test_an_item_deleted_between_pages_is_not_skipped(self):
        api = PagedApi(numbered(10), {1: lambda items: items.pop(1)})
        # Item 9 is deleted after page 1; item 6 slides into page 1's range, so a single pass misses it.
        self.assertEqual([item["id"] for item in self.read(api)], [10, 8, 7, 6, 5, 4, 3, 2, 1])

    def test_an_item_published_between_pages_is_not_repeated(self):
        api = PagedApi(numbered(10), {1: insert_first(11)})
        self.assertEqual([item["id"] for item in self.read(api)], list(range(11, 0, -1)))

    def test_an_item_that_came_and_went_cannot_hide_another(self):
        # A published item makes page 2 repeat id 5 and is gone before page 3, which would hide item 3
        # from a read that only deduplicated. It happens in both of the first two reads.
        api = PagedApi(numbered(6), {(1, 1): insert_first(100), (2, 1): delete_first,
                                     (1, 2): insert_first(101), (2, 2): delete_first})
        self.assertEqual([item["id"] for item in self.read(api, 2)], [6, 5, 4, 3, 2, 1])

    def test_a_page_that_repeats_an_id_is_refused(self):
        api = mock.Mock(get=mock.Mock(return_value=[{"id": 1}, {"id": 1}]))
        with self.assertRaisesRegex(RuntimeError, "did not hold still"):
            self.read(api, 2)
        self.assertEqual(api.get.call_count, paged_listing.LISTING_READS)

    def test_a_listing_that_never_holds_still_is_refused(self):
        api = PagedApi(numbered(1000), {number: (lambda items: items.pop(1)) for number in range(1, 200, 2)})
        with self.assertRaisesRegex(RuntimeError, "did not hold still"):
            self.read(api, 30)

    def test_a_listing_longer_than_the_page_bound_is_refused(self):
        with self.assertRaisesRegex(RuntimeError, "longer than 3 pages"):
            self.read(PagedApi(numbered(20)), 2, max_pages=3)


class GhListingTests(unittest.TestCase):
    """The call sites read through gh with the real endpoints and a small page size."""

    def setUp(self):
        patcher = mock.patch.object(paged_listing, "GH_PAGE_SIZE", 4)
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_a_listing_that_runs_past_its_timeout_is_stopped(self):
        with mock.patch.object(paged_listing.time, "monotonic", side_effect=[0, 301]), \
                mock.patch.object(paged_listing.subprocess, "check_output") as command:
            with self.assertRaises(paged_listing.subprocess.TimeoutExpired):
                paged_listing.gh_listing("endpoint")
        command.assert_not_called()

    def test_the_timeout_is_shared_by_every_read_of_one_listing(self):
        api = PagedApi(numbered(10))
        # The first pass takes pages 1 to 3 inside the budget; the second pass starts after it ran out.
        def clock():
            return 301 if len(api.pages) >= 3 else 0
        with mock.patch.object(paged_listing.time, "monotonic", side_effect=clock), \
                mock.patch.object(paged_listing.subprocess, "check_output", side_effect=api.check_output):
            with self.assertRaises(paged_listing.subprocess.TimeoutExpired):
                paged_listing.gh_listing("endpoint")
        self.assertEqual(api.pages, [1, 2, 3])

    def test_draft_listing_for_the_reservation_survives_a_release_deleted_between_pages(self):
        releases = [dict(id=number, draft=number % 2 == 0, tag_name=f"v0.1.{number}", target_commitish=f"{number:040d}")
                    for number in range(10, 0, -1)]
        api = PagedApi(releases, {1: lambda items: items.pop(1)})
        output = io.StringIO()
        with mock.patch.dict(os.environ, GITHUB_REPOSITORY="ShaulLavo/mesh"), contextlib.redirect_stdout(output), \
                mock.patch.object(paged_listing.subprocess, "check_output", side_effect=api.check_output):
            drafts.main()
        # Release 9 is deleted after page 1; draft 6 would otherwise be skipped.
        self.assertEqual(output.getvalue().splitlines(),
                         [f"v0.1.{number}\t{number:040d}" for number in (10, 8, 6, 4, 2)])


if __name__ == "__main__":
    unittest.main()
