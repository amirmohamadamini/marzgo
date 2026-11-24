#!/usr/bin/env python3
"""Startup for Marzneshin-node"""
import asyncio

from marznode.marznode import main

if __name__ == "__main__":
    asyncio.run(main())
