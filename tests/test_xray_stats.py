import unittest
from unittest.mock import AsyncMock, patch

from grpclib.const import Status
from grpclib.exceptions import GRPCError

from marznode.backends.xray.api import XrayAPI
from marznode.backends.xray.api.exceptions import XConnectionError
from marznode.backends.xray.api.proto.app.stats.command import command_pb2
from marznode.backends.xray.api.stats import (
    InboundStatsResponse, OutboundStatsResponse, StatResponse, UserStatsResponse,
)
from marznode.backends.xray.xray_backend import XrayBackend


class XrayStatsTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.backend = object.__new__(XrayBackend)
        self.backend._api = XrayAPI("127.0.0.1", 1)
        self.addCleanup(self.backend._api.close)
        stub = self.enterContext(
            patch("marznode.backends.xray.api.stats.command_grpc.StatsServiceStub")
        )
        self.query = stub.return_value.QueryStats = AsyncMock()

    async def test_sums_every_counter_and_preserves_the_public_stats_api(self):
        self.query.return_value = command_pb2.QueryStatsResponse()
        for name, count in (
            ("user>>>7.user.name>>>traffic>>>downlink", 12),
            ("user>>>5.zero>>>traffic>>>uplink", 0),
            ("user>>>7.user.name>>>traffic>>>uplink", 4),
            ("user>>>8>>>traffic>>>direction", 1),
            ("user>>>7.other>>>traffic>>>uplink", 2),
        ):
            self.query.return_value.stat.add(name=name, value=count)

        self.assertEqual(await self.backend.get_usages(), {7: 18, 5: 0, 8: 1})
        self.query.assert_awaited_once_with(
            command_pb2.QueryStatsRequest(pattern="user>>>", reset=True)
        )
        self.query.reset_mock()
        self.assertEqual(
            await self.backend.get_usages(reset=False), {7: 18, 5: 0, 8: 1}
        )
        self.query.assert_awaited_once_with(
            command_pb2.QueryStatsRequest(pattern="user>>>", reset=False)
        )
        stats = await self.backend._api.get_users_stats()
        self.assertEqual(stats[0], StatResponse("7.user.name", "user", "downlink", 12))
        self.assertEqual(len(stats), 5)

    async def test_individual_stats_keep_last_value_for_each_direction(self):
        api = self.backend._api
        for kind, query, response_type in (
            ("user", api.get_user_stats, UserStatsResponse),
            ("inbound", api.get_inbound_stats, InboundStatsResponse),
            ("outbound", api.get_outbound_stats, OutboundStatsResponse),
        ):
            with self.subTest(kind=kind):
                response = self.query.return_value = command_pb2.QueryStatsResponse()
                for direction, value in (("uplink", 4), ("other", 7), ("uplink", 9)):
                    response.stat.add(name=f"{kind}>>>example>>>traffic>>>{direction}", value=value)
                self.assertEqual(await query("example", reset=True), response_type("example", 9, 0))
                self.query.assert_awaited_with(
                    command_pb2.QueryStatsRequest(pattern=f"{kind}>>>example>>>", reset=True)
                )

    async def test_bad_rows_do_not_discard_valid_reset_counters(self):
        response = self.query.return_value = command_pb2.QueryStatsResponse()
        for name, value in (
            ("user>>>7.ok>>>traffic>>>uplink", 3),
            ("user>>>static>>>traffic>>>uplink", 2),
            ("user>>>7.extra>>>separator>>>traffic>>>uplink", 5),
            ("user>>>4294967296.large>>>traffic>>>uplink", 7),
            ("user>>>8.negative>>>traffic>>>uplink", -1),
            ("user>>>7.ok>>>traffic>>>downlink", 11),
        ):
            response.stat.add(name=name, value=value)
        with self.assertLogs("marznode.backends.xray.api.stats", level="WARNING") as logs:
            self.assertEqual(await self.backend.get_usages(), {7: 14})
        self.assertIn("3 counters, 1 totals", logs.output[0])
        self.assertNotIn("static", logs.output[0])
        self.query.assert_awaited_once_with(
            command_pb2.QueryStatsRequest(pattern="user>>>", reset=True)
        )

    async def test_preserves_grpc_error_mapping(self):
        self.query.side_effect = error = GRPCError(Status.UNAVAILABLE, "core offline")
        with self.assertRaises(XConnectionError) as raised:
            await self.backend.get_usages()
        self.assertEqual(raised.exception.details, "core offline")
        self.assertIs(raised.exception.__cause__, error)
