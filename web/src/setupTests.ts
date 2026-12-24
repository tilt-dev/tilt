// This file is detected automatically and run before tests

import "@testing-library/jest-dom"
import "blob-polyfill"
import { TextDecoder, TextEncoder } from "util"

// jsdom doesn't provide these globals, and react-router needs them.
Object.assign(global, { TextDecoder, TextEncoder })
