//go:build amd64

#include "textflag.h"

// ============================================================================
// 1. dot(h, x *float32, n int) float32
// ============================================================================

// func dotAVX2(h, x *float32, n int) float32
TEXT ·dotAVX2(SB), NOSPLIT, $0-28
	MOVQ h+0(FP), SI
	MOVQ x+8(FP), DI
	MOVQ n+16(FP), CX

	VXORPS Y0, Y0, Y0
	VXORPS Y1, Y1, Y1

	CMPQ CX, $16
	JL   dot_avx2_8

dot_avx2_loop16:
	VMOVUPS     (SI), Y2
	VMOVUPS     32(SI), Y3
	VFMADD231PS (DI), Y2, Y0
	VFMADD231PS 32(DI), Y3, Y1
	ADDQ        $64, SI
	ADDQ        $64, DI
	SUBQ        $16, CX
	CMPQ        CX, $16
	JGE         dot_avx2_loop16

	VADDPS Y1, Y0, Y0

dot_avx2_8:
	CMPQ CX, $8
	JL   dot_avx2_reduce4
	VMOVUPS     (SI), Y2
	VFMADD231PS (DI), Y2, Y0
	ADDQ        $32, SI
	ADDQ        $32, DI
	SUBQ        $8, CX

dot_avx2_reduce4:
	VEXTRACTF128 $1, Y0, X1
	VADDPS       X1, X0, X0

	CMPQ CX, $4
	JL   dot_avx2_reduce1
	VMOVUPS     (SI), X2
	VFMADD231PS (DI), X2, X0
	ADDQ        $16, SI
	ADDQ        $16, DI
	SUBQ        $4, CX

dot_avx2_reduce1:
	VSHUFPS $0xEE, X0, X0, X1
	VADDPS  X1, X0, X0
	VSHUFPS $0x55, X0, X0, X1
	VADDSS  X1, X0, X0

	TESTQ CX, CX
	JLE   dot_avx2_done

dot_avx2_tail:
	VMOVSS      (SI), X2
	VFMADD231SS (DI), X2, X0
	ADDQ        $4, SI
	ADDQ        $4, DI
	DECQ        CX
	JNZ         dot_avx2_tail

dot_avx2_done:
	VMOVSS X0, ret+24(FP)
	VZEROUPPER
	RET

// func dotSSE2(h, x *float32, n int) float32
TEXT ·dotSSE2(SB), NOSPLIT, $0-28
	MOVQ h+0(FP), SI
	MOVQ x+8(FP), DI
	MOVQ n+16(FP), CX

	XORPS X0, X0
	XORPS X1, X1

	CMPQ CX, $8
	JL   dot_sse2_4

dot_sse2_loop8:
	MOVUPS (SI), X2
	MOVUPS 16(SI), X3
	MOVUPS (DI), X4
	MOVUPS 16(DI), X5
	MULPS  X4, X2
	MULPS  X5, X3
	ADDPS  X2, X0
	ADDPS  X3, X1
	ADDQ   $32, SI
	ADDQ   $32, DI
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    dot_sse2_loop8

	ADDPS X1, X0

dot_sse2_4:
	CMPQ CX, $4
	JL   dot_sse2_reduce
	MOVUPS (SI), X2
	MOVUPS (DI), X4
	MULPS  X4, X2
	ADDPS  X2, X0
	ADDQ   $16, SI
	ADDQ   $16, DI
	SUBQ   $4, CX

dot_sse2_reduce:
	MOVAPS X0, X1
	SHUFPS $0xEE, X1, X1
	ADDPS  X1, X0
	MOVAPS X0, X1
	SHUFPS $0x55, X1, X1
	ADDSS  X1, X0

	TESTQ CX, CX
	JLE   dot_sse2_done

dot_sse2_tail:
	MOVSS (SI), X2
	MULSS (DI), X2
	ADDSS X2, X0
	ADDQ  $4, SI
	ADDQ  $4, DI
	DECQ  CX
	JNZ   dot_sse2_tail

dot_sse2_done:
	MOVSS X0, ret+24(FP)
	RET

// ============================================================================
// 2. dot2(h, k, x *float32, n int) (a, b float32)
// ============================================================================

// func dot2AVX2(h, k, x *float32, n int) (a, b float32)
TEXT ·dot2AVX2(SB), NOSPLIT, $0-40
	MOVQ h+0(FP), SI
	MOVQ k+8(FP), DI
	MOVQ x+16(FP), DX
	MOVQ n+24(FP), CX

	VXORPS Y0, Y0, Y0
	VXORPS Y1, Y1, Y1
	VXORPS Y2, Y2, Y2
	VXORPS Y3, Y3, Y3

	CMPQ CX, $16
	JL   dot2_avx2_8

dot2_avx2_loop16:
	VMOVUPS     (DX), Y4
	VMOVUPS     32(DX), Y5
	VFMADD231PS (SI), Y4, Y0
	VFMADD231PS (DI), Y4, Y2
	VFMADD231PS 32(SI), Y5, Y1
	VFMADD231PS 32(DI), Y5, Y3
	ADDQ        $64, SI
	ADDQ        $64, DI
	ADDQ        $64, DX
	SUBQ        $16, CX
	CMPQ        CX, $16
	JGE         dot2_avx2_loop16

	VADDPS Y1, Y0, Y0
	VADDPS Y3, Y2, Y2

dot2_avx2_8:
	CMPQ CX, $8
	JL   dot2_avx2_reduce4
	VMOVUPS     (DX), Y4
	VFMADD231PS (SI), Y4, Y0
	VFMADD231PS (DI), Y4, Y2
	ADDQ        $32, SI
	ADDQ        $32, DI
	ADDQ        $32, DX
	SUBQ        $8, CX

dot2_avx2_reduce4:
	VEXTRACTF128 $1, Y0, X1
	VADDPS       X1, X0, X0
	VEXTRACTF128 $1, Y2, X3
	VADDPS       X3, X2, X2

	CMPQ CX, $4
	JL   dot2_avx2_reduce1
	VMOVUPS     (DX), X4
	VFMADD231PS (SI), X4, X0
	VFMADD231PS (DI), X4, X2
	ADDQ        $16, SI
	ADDQ        $16, DI
	ADDQ        $16, DX
	SUBQ        $4, CX

dot2_avx2_reduce1:
	VSHUFPS $0xEE, X0, X0, X1
	VADDPS  X1, X0, X0
	VSHUFPS $0x55, X0, X0, X1
	VADDSS  X1, X0, X0

	VSHUFPS $0xEE, X2, X2, X3
	VADDPS  X3, X2, X2
	VSHUFPS $0x55, X2, X2, X3
	VADDSS  X3, X2, X2

	TESTQ CX, CX
	JLE   dot2_avx2_done

dot2_avx2_tail:
	VMOVSS      (DX), X4
	VFMADD231SS (SI), X4, X0
	VFMADD231SS (DI), X4, X2
	ADDQ        $4, SI
	ADDQ        $4, DI
	ADDQ        $4, DX
	DECQ        CX
	JNZ         dot2_avx2_tail

dot2_avx2_done:
	VMOVSS X0, a+32(FP)
	VMOVSS X2, b+36(FP)
	VZEROUPPER
	RET

// func dot2SSE2(h, k, x *float32, n int) (a, b float32)
TEXT ·dot2SSE2(SB), NOSPLIT, $0-40
	MOVQ h+0(FP), SI
	MOVQ k+8(FP), DI
	MOVQ x+16(FP), DX
	MOVQ n+24(FP), CX

	XORPS X0, X0
	XORPS X1, X1
	XORPS X2, X2
	XORPS X3, X3

	CMPQ CX, $8
	JL   dot2_sse2_4

dot2_sse2_loop8:
	MOVUPS (DX), X4
	MOVUPS 16(DX), X5
	MOVUPS (SI), X6
	MOVUPS 16(SI), X7
	MOVUPS (DI), X8
	MOVUPS 16(DI), X9
	MULPS  X4, X6
	MULPS  X5, X7
	MULPS  X4, X8
	MULPS  X5, X9
	ADDPS  X6, X0
	ADDPS  X7, X1
	ADDPS  X8, X2
	ADDPS  X9, X3
	ADDQ   $32, SI
	ADDQ   $32, DI
	ADDQ   $32, DX
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    dot2_sse2_loop8

	ADDPS X1, X0
	ADDPS X3, X2

dot2_sse2_4:
	CMPQ CX, $4
	JL   dot2_sse2_reduce
	MOVUPS (DX), X4
	MOVUPS (SI), X6
	MOVUPS (DI), X8
	MULPS  X4, X6
	MULPS  X4, X8
	ADDPS  X6, X0
	ADDPS  X8, X2
	ADDQ   $16, SI
	ADDQ   $16, DI
	ADDQ   $16, DX
	SUBQ   $4, CX

dot2_sse2_reduce:
	MOVAPS X0, X1
	SHUFPS $0xEE, X1, X1
	ADDPS  X1, X0
	MOVAPS X0, X1
	SHUFPS $0x55, X1, X1
	ADDSS  X1, X0

	MOVAPS X2, X3
	SHUFPS $0xEE, X3, X3
	ADDPS  X3, X2
	MOVAPS X2, X3
	SHUFPS $0x55, X3, X3
	ADDSS  X3, X2

	TESTQ CX, CX
	JLE   dot2_sse2_done

dot2_sse2_tail:
	MOVSS (DX), X4
	MOVSS (SI), X6
	MOVSS (DI), X8
	MULSS X4, X6
	MULSS X4, X8
	ADDSS X6, X0
	ADDSS X8, X2
	ADDQ  $4, SI
	ADDQ  $4, DI
	ADDQ  $4, DX
	DECQ  CX
	JNZ   dot2_sse2_tail

dot2_sse2_done:
	MOVSS X0, a+32(FP)
	MOVSS X2, b+36(FP)
	RET

// ============================================================================
// 3. dotStereo(h, x0, x1 *float32, n int) (a0, a1 float32)
// ============================================================================

// func dotStereoAVX2(h, x0, x1 *float32, n int) (a0, a1 float32)
TEXT ·dotStereoAVX2(SB), NOSPLIT, $0-40
	MOVQ h+0(FP), SI
	MOVQ x0+8(FP), DI
	MOVQ x1+16(FP), DX
	MOVQ n+24(FP), CX

	VXORPS Y0, Y0, Y0
	VXORPS Y1, Y1, Y1
	VXORPS Y2, Y2, Y2
	VXORPS Y3, Y3, Y3

	CMPQ CX, $16
	JL   dotstereo_avx2_8

dotstereo_avx2_loop16:
	VMOVUPS     (SI), Y4
	VMOVUPS     32(SI), Y5
	VFMADD231PS (DI), Y4, Y0
	VFMADD231PS (DX), Y4, Y2
	VFMADD231PS 32(DI), Y5, Y1
	VFMADD231PS 32(DX), Y5, Y3
	ADDQ        $64, SI
	ADDQ        $64, DI
	ADDQ        $64, DX
	SUBQ        $16, CX
	CMPQ        CX, $16
	JGE         dotstereo_avx2_loop16

	VADDPS Y1, Y0, Y0
	VADDPS Y3, Y2, Y2

dotstereo_avx2_8:
	CMPQ CX, $8
	JL   dotstereo_avx2_reduce4
	VMOVUPS     (SI), Y4
	VFMADD231PS (DI), Y4, Y0
	VFMADD231PS (DX), Y4, Y2
	ADDQ        $32, SI
	ADDQ        $32, DI
	ADDQ        $32, DX
	SUBQ        $8, CX

dotstereo_avx2_reduce4:
	VEXTRACTF128 $1, Y0, X1
	VADDPS       X1, X0, X0
	VEXTRACTF128 $1, Y2, X3
	VADDPS       X3, X2, X2

	CMPQ CX, $4
	JL   dotstereo_avx2_reduce1
	VMOVUPS     (SI), X4
	VFMADD231PS (DI), X4, X0
	VFMADD231PS (DX), X4, X2
	ADDQ        $16, SI
	ADDQ        $16, DI
	ADDQ        $16, DX
	SUBQ        $4, CX

dotstereo_avx2_reduce1:
	VSHUFPS $0xEE, X0, X0, X1
	VADDPS  X1, X0, X0
	VSHUFPS $0x55, X0, X0, X1
	VADDSS  X1, X0, X0

	VSHUFPS $0xEE, X2, X2, X3
	VADDPS  X3, X2, X2
	VSHUFPS $0x55, X2, X2, X3
	VADDSS  X3, X2, X2

	TESTQ CX, CX
	JLE   dotstereo_avx2_done

dotstereo_avx2_tail:
	VMOVSS      (SI), X4
	VFMADD231SS (DI), X4, X0
	VFMADD231SS (DX), X4, X2
	ADDQ        $4, SI
	ADDQ        $4, DI
	ADDQ        $4, DX
	DECQ        CX
	JNZ         dotstereo_avx2_tail

dotstereo_avx2_done:
	VMOVSS X0, a0+32(FP)
	VMOVSS X2, a1+36(FP)
	VZEROUPPER
	RET

// func dotStereoSSE2(h, x0, x1 *float32, n int) (a0, a1 float32)
TEXT ·dotStereoSSE2(SB), NOSPLIT, $0-40
	MOVQ h+0(FP), SI
	MOVQ x0+8(FP), DI
	MOVQ x1+16(FP), DX
	MOVQ n+24(FP), CX

	XORPS X0, X0
	XORPS X1, X1
	XORPS X2, X2
	XORPS X3, X3

	CMPQ CX, $8
	JL   dotstereo_sse2_4

dotstereo_sse2_loop8:
	MOVUPS (SI), X4
	MOVUPS 16(SI), X5
	MOVUPS (DI), X6
	MOVUPS 16(DI), X7
	MOVUPS (DX), X8
	MOVUPS 16(DX), X9
	MULPS  X4, X6
	MULPS  X5, X7
	MULPS  X4, X8
	MULPS  X5, X9
	ADDPS  X6, X0
	ADDPS  X7, X1
	ADDPS  X8, X2
	ADDPS  X9, X3
	ADDQ   $32, SI
	ADDQ   $32, DI
	ADDQ   $32, DX
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    dotstereo_sse2_loop8

	ADDPS X1, X0
	ADDPS X3, X2

dotstereo_sse2_4:
	CMPQ CX, $4
	JL   dotstereo_sse2_reduce
	MOVUPS (SI), X4
	MOVUPS (DI), X6
	MOVUPS (DX), X8
	MULPS  X4, X6
	MULPS  X4, X8
	ADDPS  X6, X0
	ADDPS  X8, X2
	ADDQ   $16, SI
	ADDQ   $16, DI
	ADDQ   $16, DX
	SUBQ   $4, CX

dotstereo_sse2_reduce:
	MOVAPS X0, X1
	SHUFPS $0xEE, X1, X1
	ADDPS  X1, X0
	MOVAPS X0, X1
	SHUFPS $0x55, X1, X1
	ADDSS  X1, X0

	MOVAPS X2, X3
	SHUFPS $0xEE, X3, X3
	ADDPS  X3, X2
	MOVAPS X2, X3
	SHUFPS $0x55, X3, X3
	ADDSS  X3, X2

	TESTQ CX, CX
	JLE   dotstereo_sse2_done

dotstereo_sse2_tail:
	MOVSS (SI), X4
	MOVSS (DI), X6
	MOVSS (DX), X8
	MULSS X4, X6
	MULSS X4, X8
	ADDSS X6, X0
	ADDSS X8, X2
	ADDQ  $4, SI
	ADDQ  $4, DI
	ADDQ  $4, DX
	DECQ  CX
	JNZ   dotstereo_sse2_tail

dotstereo_sse2_done:
	MOVSS X0, a0+32(FP)
	MOVSS X2, a1+36(FP)
	RET

// ============================================================================
// 4. dot2Stereo(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)
// ============================================================================

// func dot2StereoAVX2(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)
TEXT ·dot2StereoAVX2(SB), NOSPLIT, $0-56
	MOVQ h+0(FP), SI
	MOVQ k+8(FP), DI
	MOVQ x0+16(FP), DX
	MOVQ x1+24(FP), R8
	MOVQ n+32(FP), CX

	VXORPS Y0, Y0, Y0 // a0 = h · x0
	VXORPS Y1, Y1, Y1 // b0 = k · x0
	VXORPS Y2, Y2, Y2 // a1 = h · x1
	VXORPS Y3, Y3, Y3 // b1 = k · x1

	CMPQ CX, $8
	JL   dot2stereo_avx2_reduce4

dot2stereo_avx2_loop8:
	VMOVUPS     (SI), Y4 // h
	VMOVUPS     (DI), Y5 // k
	VMOVUPS     (DX), Y6 // x0
	VMOVUPS     (R8), Y7 // x1
	VFMADD231PS Y4, Y6, Y0
	VFMADD231PS Y5, Y6, Y1
	VFMADD231PS Y4, Y7, Y2
	VFMADD231PS Y5, Y7, Y3
	ADDQ        $32, SI
	ADDQ        $32, DI
	ADDQ        $32, DX
	ADDQ        $32, R8
	SUBQ        $8, CX
	CMPQ        CX, $8
	JGE         dot2stereo_avx2_loop8

dot2stereo_avx2_reduce4:
	VEXTRACTF128 $1, Y0, X4
	VADDPS       X4, X0, X0
	VEXTRACTF128 $1, Y1, X5
	VADDPS       X5, X1, X1
	VEXTRACTF128 $1, Y2, X6
	VADDPS       X6, X2, X2
	VEXTRACTF128 $1, Y3, X7
	VADDPS       X7, X3, X3

	CMPQ CX, $4
	JL   dot2stereo_avx2_reduce1
	VMOVUPS     (SI), X4
	VMOVUPS     (DI), X5
	VMOVUPS     (DX), X6
	VMOVUPS     (R8), X7
	VFMADD231PS X4, X6, X0
	VFMADD231PS X5, X6, X1
	VFMADD231PS X4, X7, X2
	VFMADD231PS X5, X7, X3
	ADDQ        $16, SI
	ADDQ        $16, DI
	ADDQ        $16, DX
	ADDQ        $16, R8
	SUBQ        $4, CX

dot2stereo_avx2_reduce1:
	VSHUFPS $0xEE, X0, X0, X4
	VADDPS  X4, X0, X0
	VSHUFPS $0x55, X0, X0, X4
	VADDSS  X4, X0, X0

	VSHUFPS $0xEE, X1, X1, X4
	VADDPS  X4, X1, X1
	VSHUFPS $0x55, X1, X1, X4
	VADDSS  X4, X1, X1

	VSHUFPS $0xEE, X2, X2, X4
	VADDPS  X4, X2, X2
	VSHUFPS $0x55, X2, X2, X4
	VADDSS  X4, X2, X2

	VSHUFPS $0xEE, X3, X3, X4
	VADDPS  X4, X3, X3
	VSHUFPS $0x55, X3, X3, X4
	VADDSS  X4, X3, X3

	TESTQ CX, CX
	JLE   dot2stereo_avx2_done

dot2stereo_avx2_tail:
	VMOVSS      (SI), X4
	VMOVSS      (DI), X5
	VMOVSS      (DX), X6
	VMOVSS      (R8), X7
	VFMADD231SS X4, X6, X0
	VFMADD231SS X5, X6, X1
	VFMADD231SS X4, X7, X2
	VFMADD231SS X5, X7, X3
	ADDQ        $4, SI
	ADDQ        $4, DI
	ADDQ        $4, DX
	ADDQ        $4, R8
	DECQ        CX
	JNZ         dot2stereo_avx2_tail

dot2stereo_avx2_done:
	VMOVSS X0, a0+40(FP)
	VMOVSS X1, b0+44(FP)
	VMOVSS X2, a1+48(FP)
	VMOVSS X3, b1+52(FP)
	VZEROUPPER
	RET

// func dot2StereoSSE2(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)
TEXT ·dot2StereoSSE2(SB), NOSPLIT, $0-56
	MOVQ h+0(FP), SI
	MOVQ k+8(FP), DI
	MOVQ x0+16(FP), DX
	MOVQ x1+24(FP), R8
	MOVQ n+32(FP), CX

	XORPS X0, X0 // a0
	XORPS X1, X1 // b0
	XORPS X2, X2 // a1
	XORPS X3, X3 // b1

	CMPQ CX, $4
	JL   dot2stereo_sse2_reduce

dot2stereo_sse2_loop4:
	MOVUPS (SI), X4 // h
	MOVUPS (DI), X5 // k
	MOVUPS (DX), X6 // x0
	MOVUPS (R8), X7 // x1
	MOVAPS X4, X8
	MULPS  X6, X8
	ADDPS  X8, X0
	MOVAPS X5, X9
	MULPS  X6, X9
	ADDPS  X9, X1
	MULPS  X7, X4
	ADDPS  X4, X2
	MULPS  X7, X5
	ADDPS  X5, X3
	ADDQ   $16, SI
	ADDQ   $16, DI
	ADDQ   $16, DX
	ADDQ   $16, R8
	SUBQ   $4, CX
	CMPQ   CX, $4
	JGE    dot2stereo_sse2_loop4

dot2stereo_sse2_reduce:
	MOVAPS X0, X4
	SHUFPS $0xEE, X4, X4
	ADDPS  X4, X0
	MOVAPS X0, X4
	SHUFPS $0x55, X4, X4
	ADDSS  X4, X0

	MOVAPS X1, X4
	SHUFPS $0xEE, X4, X4
	ADDPS  X4, X1
	MOVAPS X1, X4
	SHUFPS $0x55, X4, X4
	ADDSS  X4, X1

	MOVAPS X2, X4
	SHUFPS $0xEE, X4, X4
	ADDPS  X4, X2
	MOVAPS X2, X4
	SHUFPS $0x55, X4, X4
	ADDSS  X4, X2

	MOVAPS X3, X4
	SHUFPS $0xEE, X4, X4
	ADDPS  X4, X3
	MOVAPS X3, X4
	SHUFPS $0x55, X4, X4
	ADDSS  X4, X3

	TESTQ CX, CX
	JLE   dot2stereo_sse2_done

dot2stereo_sse2_tail:
	MOVSS  (SI), X4
	MOVSS  (DI), X5
	MOVSS  (DX), X6
	MOVSS  (R8), X7
	MOVAPS X4, X8
	MULSS  X6, X8
	ADDSS  X8, X0
	MOVAPS X5, X9
	MULSS  X6, X9
	ADDSS  X9, X1
	MULSS  X7, X4
	ADDSS  X4, X2
	MULSS  X7, X5
	ADDSS  X5, X3
	ADDQ   $4, SI
	ADDQ   $4, DI
	ADDQ   $4, DX
	ADDQ   $4, R8
	DECQ   CX
	JNZ    dot2stereo_sse2_tail

dot2stereo_sse2_done:
	MOVSS X0, a0+40(FP)
	MOVSS X1, b0+44(FP)
	MOVSS X2, a1+48(FP)
	MOVSS X3, b1+52(FP)
	RET

// ============================================================================
// 5. MixAdd(dst, src *float32, n int)
// ============================================================================

// func mixAddAVX2(dst, src *float32, n int)
TEXT ·mixAddAVX2(SB), NOSPLIT, $0-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX

	CMPQ CX, $16
	JL   mixadd_avx2_8

mixadd_avx2_loop16:
	VMOVUPS (DI), Y0
	VMOVUPS 32(DI), Y1
	VADDPS  (SI), Y0, Y0
	VADDPS  32(SI), Y1, Y1
	VMOVUPS Y0, (DI)
	VMOVUPS Y1, 32(DI)
	ADDQ    $64, DI
	ADDQ    $64, SI
	SUBQ    $16, CX
	CMPQ    CX, $16
	JGE     mixadd_avx2_loop16

mixadd_avx2_8:
	CMPQ CX, $8
	JL   mixadd_avx2_4
	VMOVUPS (DI), Y0
	VADDPS  (SI), Y0, Y0
	VMOVUPS Y0, (DI)
	ADDQ    $32, DI
	ADDQ    $32, SI
	SUBQ    $8, CX

mixadd_avx2_4:
	CMPQ CX, $4
	JL   mixadd_avx2_tail_check
	VMOVUPS (DI), X0
	VADDPS  (SI), X0, X0
	VMOVUPS X0, (DI)
	ADDQ    $16, DI
	ADDQ    $16, SI
	SUBQ    $4, CX

mixadd_avx2_tail_check:
	TESTQ CX, CX
	JLE   mixadd_avx2_done

mixadd_avx2_tail:
	VMOVSS (DI), X0
	VADDSS (SI), X0, X0
	VMOVSS X0, (DI)
	ADDQ   $4, DI
	ADDQ   $4, SI
	DECQ   CX
	JNZ    mixadd_avx2_tail

mixadd_avx2_done:
	VZEROUPPER
	RET

// func mixAddSSE2(dst, src *float32, n int)
TEXT ·mixAddSSE2(SB), NOSPLIT, $0-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX

	CMPQ CX, $8
	JL   mixadd_sse2_4

mixadd_sse2_loop8:
	MOVUPS (DI), X0
	MOVUPS 16(DI), X1
	MOVUPS (SI), X2
	MOVUPS 16(SI), X3
	ADDPS  X2, X0
	ADDPS  X3, X1
	MOVUPS X0, (DI)
	MOVUPS X1, 16(DI)
	ADDQ   $32, DI
	ADDQ   $32, SI
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    mixadd_sse2_loop8

mixadd_sse2_4:
	CMPQ CX, $4
	JL   mixadd_sse2_tail_check
	MOVUPS (DI), X0
	MOVUPS (SI), X2
	ADDPS  X2, X0
	MOVUPS X0, (DI)
	ADDQ   $16, DI
	ADDQ   $16, SI
	SUBQ   $4, CX

mixadd_sse2_tail_check:
	TESTQ CX, CX
	JLE   mixadd_sse2_done

mixadd_sse2_tail:
	MOVSS (DI), X0
	ADDSS (SI), X0
	MOVSS X0, (DI)
	ADDQ  $4, DI
	ADDQ  $4, SI
	DECQ  CX
	JNZ   mixadd_sse2_tail

mixadd_sse2_done:
	RET

// ============================================================================
// 6. MixAddScale(dst, src *float32, n int, gain float32)
// ============================================================================

// func mixAddScaleAVX2(dst, src *float32, n int, gain float32)
TEXT ·mixAddScaleAVX2(SB), NOSPLIT, $0-28
	MOVQ         dst+0(FP), DI
	MOVQ         src+8(FP), SI
	MOVQ         n+16(FP), CX
	VBROADCASTSS gain+24(FP), Y4

	CMPQ CX, $16
	JL   mixaddscale_avx2_8

mixaddscale_avx2_loop16:
	VMOVUPS     (DI), Y0
	VMOVUPS     32(DI), Y1
	VFMADD231PS (SI), Y4, Y0
	VFMADD231PS 32(SI), Y4, Y1
	VMOVUPS     Y0, (DI)
	VMOVUPS     Y1, 32(DI)
	ADDQ        $64, DI
	ADDQ        $64, SI
	SUBQ        $16, CX
	CMPQ        CX, $16
	JGE         mixaddscale_avx2_loop16

mixaddscale_avx2_8:
	CMPQ CX, $8
	JL   mixaddscale_avx2_4
	VMOVUPS     (DI), Y0
	VFMADD231PS (SI), Y4, Y0
	VMOVUPS     Y0, (DI)
	ADDQ        $32, DI
	ADDQ        $32, SI
	SUBQ        $8, CX

mixaddscale_avx2_4:
	CMPQ CX, $4
	JL   mixaddscale_avx2_tail_check
	VMOVUPS     (DI), X0
	VFMADD231PS (SI), X4, X0
	VMOVUPS     X0, (DI)
	ADDQ        $16, DI
	ADDQ        $16, SI
	SUBQ        $4, CX

mixaddscale_avx2_tail_check:
	TESTQ CX, CX
	JLE   mixaddscale_avx2_done

mixaddscale_avx2_tail:
	VMOVSS      (DI), X0
	VFMADD231SS (SI), X4, X0
	VMOVSS      X0, (DI)
	ADDQ        $4, DI
	ADDQ        $4, SI
	DECQ        CX
	JNZ         mixaddscale_avx2_tail

mixaddscale_avx2_done:
	VZEROUPPER
	RET

// func mixAddScaleSSE2(dst, src *float32, n int, gain float32)
TEXT ·mixAddScaleSSE2(SB), NOSPLIT, $0-28
	MOVQ   dst+0(FP), DI
	MOVQ   src+8(FP), SI
	MOVQ   n+16(FP), CX
	MOVSS  gain+24(FP), X4
	SHUFPS $0x00, X4, X4

	CMPQ CX, $8
	JL   mixaddscale_sse2_4

mixaddscale_sse2_loop8:
	MOVUPS (SI), X0
	MOVUPS 16(SI), X1
	MULPS  X4, X0
	MULPS  X4, X1
	MOVUPS (DI), X2
	MOVUPS 16(DI), X3
	ADDPS  X0, X2
	ADDPS  X1, X3
	MOVUPS X2, (DI)
	MOVUPS X3, 16(DI)
	ADDQ   $32, DI
	ADDQ   $32, SI
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    mixaddscale_sse2_loop8

mixaddscale_sse2_4:
	CMPQ CX, $4
	JL   mixaddscale_sse2_tail_check
	MOVUPS (SI), X0
	MULPS  X4, X0
	MOVUPS (DI), X2
	ADDPS  X0, X2
	MOVUPS X2, (DI)
	ADDQ   $16, DI
	ADDQ   $16, SI
	SUBQ   $4, CX

mixaddscale_sse2_tail_check:
	TESTQ CX, CX
	JLE   mixaddscale_sse2_done

mixaddscale_sse2_tail:
	MOVSS (SI), X0
	MULSS X4, X0
	MOVSS (DI), X2
	ADDSS X0, X2
	MOVSS X2, (DI)
	ADDQ  $4, DI
	ADDQ  $4, SI
	DECQ  CX
	JNZ   mixaddscale_sse2_tail

mixaddscale_sse2_done:
	RET

// ============================================================================
// 7. Scale(dst *float32, n int, gain float32)
// ============================================================================

// func scaleAVX2(dst *float32, n int, gain float32)
TEXT ·scaleAVX2(SB), NOSPLIT, $0-20
	MOVQ         dst+0(FP), DI
	MOVQ         n+8(FP), CX
	VBROADCASTSS gain+16(FP), Y4

	CMPQ CX, $16
	JL   scale_avx2_8

scale_avx2_loop16:
	VMULPS  (DI), Y4, Y0
	VMULPS  32(DI), Y4, Y1
	VMOVUPS Y0, (DI)
	VMOVUPS Y1, 32(DI)
	ADDQ    $64, DI
	SUBQ    $16, CX
	CMPQ    CX, $16
	JGE     scale_avx2_loop16

scale_avx2_8:
	CMPQ CX, $8
	JL   scale_avx2_4
	VMULPS  (DI), Y4, Y0
	VMOVUPS Y0, (DI)
	ADDQ    $32, DI
	SUBQ    $8, CX

scale_avx2_4:
	CMPQ CX, $4
	JL   scale_avx2_tail_check
	VMULPS  (DI), X4, X0
	VMOVUPS X0, (DI)
	ADDQ    $16, DI
	SUBQ    $4, CX

scale_avx2_tail_check:
	TESTQ CX, CX
	JLE   scale_avx2_done

scale_avx2_tail:
	VMULSS (DI), X4, X0
	VMOVSS X0, (DI)
	ADDQ   $4, DI
	DECQ   CX
	JNZ    scale_avx2_tail

scale_avx2_done:
	VZEROUPPER
	RET

// func scaleSSE2(dst *float32, n int, gain float32)
TEXT ·scaleSSE2(SB), NOSPLIT, $0-20
	MOVQ   dst+0(FP), DI
	MOVQ   n+8(FP), CX
	MOVSS  gain+16(FP), X4
	SHUFPS $0x00, X4, X4

	CMPQ CX, $8
	JL   scale_sse2_4

scale_sse2_loop8:
	MOVUPS (DI), X0
	MOVUPS 16(DI), X1
	MULPS  X4, X0
	MULPS  X4, X1
	MOVUPS X0, (DI)
	MOVUPS X1, 16(DI)
	ADDQ   $32, DI
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    scale_sse2_loop8

scale_sse2_4:
	CMPQ CX, $4
	JL   scale_sse2_tail_check
	MOVUPS (DI), X0
	MULPS  X4, X0
	MOVUPS X0, (DI)
	ADDQ   $16, DI
	SUBQ   $4, CX

scale_sse2_tail_check:
	TESTQ CX, CX
	JLE   scale_sse2_done

scale_sse2_tail:
	MOVSS (DI), X0
	MULSS X4, X0
	MOVSS X0, (DI)
	ADDQ  $4, DI
	DECQ  CX
	JNZ   scale_sse2_tail

scale_sse2_done:
	RET

// ============================================================================
// 8. Clamp(dst *float32, n int)
// ============================================================================
// Note on x86 MAXPS/MINPS operand order:
//   VMAXPS v, negOne, res  computes  (negOne > v) ? negOne : v
//   VMINPS v, posOne, res  computes  (posOne < v) ? posOne : v
// Putting the constant in src1 (VEX.vvvv / SSE2 dst) ensures finite, +/-Inf,
// -0.0, and NaN all match Go's min(max(v, -1), 1) bit-for-bit.

// func clampAVX2(dst *float32, n int)
TEXT ·clampAVX2(SB), NOSPLIT, $0-16
	MOVQ         dst+0(FP), DI
	MOVQ         n+8(FP), CX
	MOVL         $0xBF800000, AX // -1.0
	VMOVD        AX, X6
	VBROADCASTSS X6, Y6
	MOVL         $0x3F800000, AX // +1.0
	VMOVD        AX, X7
	VBROADCASTSS X7, Y7

	CMPQ CX, $16
	JL   clamp_avx2_8

clamp_avx2_loop16:
	VMAXPS  (DI), Y6, Y0
	VMAXPS  32(DI), Y6, Y1
	VMINPS  Y0, Y7, Y0
	VMINPS  Y1, Y7, Y1
	VMOVUPS Y0, (DI)
	VMOVUPS Y1, 32(DI)
	ADDQ    $64, DI
	SUBQ    $16, CX
	CMPQ    CX, $16
	JGE     clamp_avx2_loop16

clamp_avx2_8:
	CMPQ CX, $8
	JL   clamp_avx2_4
	VMAXPS  (DI), Y6, Y0
	VMINPS  Y0, Y7, Y0
	VMOVUPS Y0, (DI)
	ADDQ    $32, DI
	SUBQ    $8, CX

clamp_avx2_4:
	CMPQ CX, $4
	JL   clamp_avx2_tail_check
	VMAXPS  (DI), X6, X0
	VMINPS  X0, X7, X0
	VMOVUPS X0, (DI)
	ADDQ    $16, DI
	SUBQ    $4, CX

clamp_avx2_tail_check:
	TESTQ CX, CX
	JLE   clamp_avx2_done

clamp_avx2_tail:
	VMAXSS (DI), X6, X0
	VMINSS X0, X7, X0
	VMOVSS X0, (DI)
	ADDQ   $4, DI
	DECQ   CX
	JNZ    clamp_avx2_tail

clamp_avx2_done:
	VZEROUPPER
	RET

// func clampSSE2(dst *float32, n int)
TEXT ·clampSSE2(SB), NOSPLIT, $0-16
	MOVQ   dst+0(FP), DI
	MOVQ   n+8(FP), CX
	MOVL   $0xBF800000, AX // -1.0
	MOVD   AX, X6
	SHUFPS $0x00, X6, X6
	MOVL   $0x3F800000, AX // +1.0
	MOVD   AX, X7
	SHUFPS $0x00, X7, X7

	CMPQ CX, $8
	JL   clamp_sse2_4

clamp_sse2_loop8:
	MOVUPS (DI), X0
	MOVUPS 16(DI), X1
	MOVAPS X6, X2
	MOVAPS X6, X3
	MAXPS  X0, X2 // (-1 > v) ? -1 : v
	MAXPS  X1, X3
	MOVAPS X7, X0
	MOVAPS X7, X1
	MINPS  X2, X0 // (+1 < v') ? +1 : v'
	MINPS  X3, X1
	MOVUPS X0, (DI)
	MOVUPS X1, 16(DI)
	ADDQ   $32, DI
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    clamp_sse2_loop8

clamp_sse2_4:
	CMPQ CX, $4
	JL   clamp_sse2_tail_check
	MOVUPS (DI), X0
	MOVAPS X6, X2
	MAXPS  X0, X2
	MOVAPS X7, X0
	MINPS  X2, X0
	MOVUPS X0, (DI)
	ADDQ   $16, DI
	SUBQ   $4, CX

clamp_sse2_tail_check:
	TESTQ CX, CX
	JLE   clamp_sse2_done

clamp_sse2_tail:
	MOVSS  (DI), X0
	MOVAPS X6, X2
	MAXSS  X0, X2
	MOVAPS X7, X0
	MINSS  X2, X0
	MOVSS  X0, (DI)
	ADDQ   $4, DI
	DECQ   CX
	JNZ    clamp_sse2_tail

clamp_sse2_done:
	RET

// ============================================================================
// 9. ScaleClamp(dst *float32, n int, gain float32)
// ============================================================================

// func scaleClampAVX2(dst *float32, n int, gain float32)
TEXT ·scaleClampAVX2(SB), NOSPLIT, $0-20
	MOVQ         dst+0(FP), DI
	MOVQ         n+8(FP), CX
	VBROADCASTSS gain+16(FP), Y5
	MOVL         $0xBF800000, AX // -1.0
	VMOVD        AX, X6
	VBROADCASTSS X6, Y6
	MOVL         $0x3F800000, AX // +1.0
	VMOVD        AX, X7
	VBROADCASTSS X7, Y7

	CMPQ CX, $16
	JL   scaleclamp_avx2_8

scaleclamp_avx2_loop16:
	VMULPS  (DI), Y5, Y0
	VMULPS  32(DI), Y5, Y1
	VMAXPS  Y0, Y6, Y0
	VMAXPS  Y1, Y6, Y1
	VMINPS  Y0, Y7, Y0
	VMINPS  Y1, Y7, Y1
	VMOVUPS Y0, (DI)
	VMOVUPS Y1, 32(DI)
	ADDQ    $64, DI
	SUBQ    $16, CX
	CMPQ    CX, $16
	JGE     scaleclamp_avx2_loop16

scaleclamp_avx2_8:
	CMPQ CX, $8
	JL   scaleclamp_avx2_4
	VMULPS  (DI), Y5, Y0
	VMAXPS  Y0, Y6, Y0
	VMINPS  Y0, Y7, Y0
	VMOVUPS Y0, (DI)
	ADDQ    $32, DI
	SUBQ    $8, CX

scaleclamp_avx2_4:
	CMPQ CX, $4
	JL   scaleclamp_avx2_tail_check
	VMULPS  (DI), X5, X0
	VMAXPS  X0, X6, X0
	VMINPS  X0, X7, X0
	VMOVUPS X0, (DI)
	ADDQ    $16, DI
	SUBQ    $4, CX

scaleclamp_avx2_tail_check:
	TESTQ CX, CX
	JLE   scaleclamp_avx2_done

scaleclamp_avx2_tail:
	VMULSS (DI), X5, X0
	VMAXSS X0, X6, X0
	VMINSS X0, X7, X0
	VMOVSS X0, (DI)
	ADDQ   $4, DI
	DECQ   CX
	JNZ    scaleclamp_avx2_tail

scaleclamp_avx2_done:
	VZEROUPPER
	RET

// func scaleClampSSE2(dst *float32, n int, gain float32)
TEXT ·scaleClampSSE2(SB), NOSPLIT, $0-20
	MOVQ   dst+0(FP), DI
	MOVQ   n+8(FP), CX
	MOVSS  gain+16(FP), X5
	SHUFPS $0x00, X5, X5
	MOVL   $0xBF800000, AX // -1.0
	MOVD   AX, X6
	SHUFPS $0x00, X6, X6
	MOVL   $0x3F800000, AX // +1.0
	MOVD   AX, X7
	SHUFPS $0x00, X7, X7

	CMPQ CX, $8
	JL   scaleclamp_sse2_4

scaleclamp_sse2_loop8:
	MOVUPS (DI), X0
	MOVUPS 16(DI), X1
	MULPS  X5, X0
	MULPS  X5, X1
	MOVAPS X6, X2
	MOVAPS X6, X3
	MAXPS  X0, X2
	MAXPS  X1, X3
	MOVAPS X7, X0
	MOVAPS X7, X1
	MINPS  X2, X0
	MINPS  X3, X1
	MOVUPS X0, (DI)
	MOVUPS X1, 16(DI)
	ADDQ   $32, DI
	SUBQ   $8, CX
	CMPQ   CX, $8
	JGE    scaleclamp_sse2_loop8

scaleclamp_sse2_4:
	CMPQ CX, $4
	JL   scaleclamp_sse2_tail_check
	MOVUPS (DI), X0
	MULPS  X5, X0
	MOVAPS X6, X2
	MAXPS  X0, X2
	MOVAPS X7, X0
	MINPS  X2, X0
	MOVUPS X0, (DI)
	ADDQ   $16, DI
	SUBQ   $4, CX

scaleclamp_sse2_tail_check:
	TESTQ CX, CX
	JLE   scaleclamp_sse2_done

scaleclamp_sse2_tail:
	MOVSS  (DI), X0
	MULSS  X5, X0
	MOVAPS X6, X2
	MAXSS  X0, X2
	MOVAPS X7, X0
	MINSS  X2, X0
	MOVSS  X0, (DI)
	ADDQ   $4, DI
	DECQ   CX
	JNZ    scaleclamp_sse2_tail

scaleclamp_sse2_done:
	RET

// ============================================================================
// 10. StatsMono(s *float32, n int) (minV, maxV float32, sumSq float64)
// ============================================================================
// Caller guarantees n >= 1. If any sample is NaN, sumSq becomes NaN and the
// Go wrapper falls back to statsMonoRef.

// func statsMonoAVX2(s *float32, n int) (minV, maxV float32, sumSq float64)
TEXT ·statsMonoAVX2(SB), NOSPLIT, $0-32
	MOVQ         s+0(FP), SI
	MOVQ         n+8(FP), CX
	VBROADCASTSS (SI), Y0    // vMin initialized to s[0]
	VMOVAPS      Y0, Y1      // vMax initialized to s[0]
	VXORPD       Y2, Y2, Y2  // sumSqA (4 x float64)
	VXORPD       Y3, Y3, Y3  // sumSqB (4 x float64)

	CMPQ CX, $8
	JL   statsmono_avx2_reduce4

statsmono_avx2_loop8:
	VMOVUPS      (SI), Y4
	VMINPS       Y4, Y0, Y0
	VMAXPS       Y4, Y1, Y1
	VCVTPS2PD    X4, Y5
	VEXTRACTF128 $1, Y4, X6
	VCVTPS2PD    X6, Y6
	VFMADD231PD  Y5, Y5, Y2
	VFMADD231PD  Y6, Y6, Y3
	ADDQ         $32, SI
	SUBQ         $8, CX
	CMPQ         CX, $8
	JGE          statsmono_avx2_loop8

	VADDPD Y3, Y2, Y2

statsmono_avx2_reduce4:
	VEXTRACTF128 $1, Y0, X4
	VMINPS       X4, X0, X0
	VEXTRACTF128 $1, Y1, X4
	VMAXPS       X4, X1, X1

	CMPQ CX, $4
	JL   statsmono_avx2_reduce1
	VMOVUPS     (SI), X4
	VMINPS      X4, X0, X0
	VMAXPS      X4, X1, X1
	VCVTPS2PD   X4, Y5
	VFMADD231PD Y5, Y5, Y2
	ADDQ        $16, SI
	SUBQ        $4, CX

statsmono_avx2_reduce1:
	VSHUFPS $0xEE, X0, X0, X4
	VMINPS  X4, X0, X0
	VSHUFPS $0x55, X0, X0, X4
	VMINSS  X4, X0, X0

	VSHUFPS $0xEE, X1, X1, X4
	VMAXPS  X4, X1, X1
	VSHUFPS $0x55, X1, X1, X4
	VMAXSS  X4, X1, X1

	VEXTRACTF128 $1, Y2, X4
	VADDPD       X4, X2, X2
	VUNPCKHPD    X2, X2, X4
	VADDSD       X4, X2, X2

	TESTQ CX, CX
	JLE   statsmono_avx2_done

statsmono_avx2_tail:
	VMOVSS      (SI), X4
	VMINSS      X4, X0, X0
	VMAXSS      X4, X1, X1
	VCVTSS2SD   X4, X4, X5
	VFMADD231SD X5, X5, X2
	ADDQ        $4, SI
	DECQ        CX
	JNZ         statsmono_avx2_tail

statsmono_avx2_done:
	VMOVSS X0, minV+16(FP)
	VMOVSS X1, maxV+20(FP)
	VMOVSD X2, sumSq+24(FP)
	VZEROUPPER
	RET

// func statsMonoSSE2(s *float32, n int) (minV, maxV float32, sumSq float64)
TEXT ·statsMonoSSE2(SB), NOSPLIT, $0-32
	MOVQ   s+0(FP), SI
	MOVQ   n+8(FP), CX
	MOVSS  (SI), X0
	SHUFPS $0x00, X0, X0
	MOVAPS X0, X1        // vMax = vMin = s[0]
	XORPD  X2, X2        // sumSqA (2 x float64)
	XORPD  X3, X3        // sumSqB (2 x float64)

	CMPQ CX, $4
	JL   statsmono_sse2_reduce

statsmono_sse2_loop4:
	MOVUPS   (SI), X4
	MINPS    X4, X0
	MAXPS    X4, X1
	CVTPS2PD X4, X5
	SHUFPS   $0xEE, X4, X4
	CVTPS2PD X4, X6
	MULPD    X5, X5
	MULPD    X6, X6
	ADDPD    X5, X2
	ADDPD    X6, X3
	ADDQ     $16, SI
	SUBQ     $4, CX
	CMPQ     CX, $4
	JGE      statsmono_sse2_loop4

	ADDPD X3, X2

statsmono_sse2_reduce:
	MOVAPS X0, X4
	SHUFPS $0xEE, X4, X4
	MINPS  X4, X0
	MOVAPS X0, X4
	SHUFPS $0x55, X4, X4
	MINSS  X4, X0

	MOVAPS X1, X4
	SHUFPS $0xEE, X4, X4
	MAXPS  X4, X1
	MOVAPS X1, X4
	SHUFPS $0x55, X4, X4
	MAXSS  X4, X1

	MOVAPD   X2, X4
	UNPCKHPD X4, X4
	ADDSD    X4, X2

	TESTQ CX, CX
	JLE   statsmono_sse2_done

statsmono_sse2_tail:
	MOVSS    (SI), X4
	MINSS    X4, X0
	MAXSS    X4, X1
	CVTSS2SD X4, X4
	MULSD    X4, X4
	ADDSD    X4, X2
	ADDQ     $4, SI
	DECQ     CX
	JNZ      statsmono_sse2_tail

statsmono_sse2_done:
	MOVSS X0, minV+16(FP)
	MOVSS X1, maxV+20(FP)
	MOVSD X2, sumSq+24(FP)
	RET

// ============================================================================
// 11. StatsStereo(s *float32, pairs int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)
// ============================================================================
// Caller guarantees pairs >= 1 (len(s) >= 2). If any sample in either channel
// is NaN, the corresponding sumSq becomes NaN and the Go wrapper falls back to
// statsStereoRef.

// func statsStereoAVX2(s *float32, pairs int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)
TEXT ·statsStereoAVX2(SB), NOSPLIT, $0-48
	MOVQ         s+0(FP), SI
	MOVQ         pairs+8(FP), CX
	VBROADCASTSS (SI), Y0        // min0 = s[0] (L0)
	VMOVAPS      Y0, Y1          // max0 = s[0]
	VBROADCASTSS 4(SI), Y2       // min1 = s[1] (R0)
	VMOVAPS      Y2, Y3          // max1 = s[1]
	VXORPD       Y4, Y4, Y4      // sumSq0 (4 x float64)
	VXORPD       Y5, Y5, Y5      // sumSq1 (4 x float64)

	CMPQ CX, $8
	JL   statsstereo_avx2_reduce4

statsstereo_avx2_loop8:
	// 8 stereo pairs = 16 float32s = 64 bytes:
	// Y6 = [L0, R0, L1, R1 | L2, R2, L3, R3]
	// Y7 = [L4, R4, L5, R5 | L6, R6, L7, R7]
	// VSHUFPS $0x88 -> [L0, L1, L4, L5 | L2, L3, L6, L7] (all 8 L samples)
	// VSHUFPS $0xDD -> [R0, R1, R4, R5 | R2, R3, R6, R7] (all 8 R samples)
	VMOVUPS      (SI), Y6
	VMOVUPS      32(SI), Y7
	VSHUFPS      $0x88, Y7, Y6, Y8
	VSHUFPS      $0xDD, Y7, Y6, Y9
	VMINPS       Y8, Y0, Y0
	VMAXPS       Y8, Y1, Y1
	VMINPS       Y9, Y2, Y2
	VMAXPS       Y9, Y3, Y3
	VCVTPS2PD    X8, Y10
	VEXTRACTF128 $1, Y8, X11
	VCVTPS2PD    X11, Y11
	VFMADD231PD  Y10, Y10, Y4
	VFMADD231PD  Y11, Y11, Y4
	VCVTPS2PD    X9, Y10
	VEXTRACTF128 $1, Y9, X11
	VCVTPS2PD    X11, Y11
	VFMADD231PD  Y10, Y10, Y5
	VFMADD231PD  Y11, Y11, Y5
	ADDQ         $64, SI
	SUBQ         $8, CX
	CMPQ         CX, $8
	JGE          statsstereo_avx2_loop8

statsstereo_avx2_reduce4:
	VEXTRACTF128 $1, Y0, X6
	VMINPS       X6, X0, X0
	VEXTRACTF128 $1, Y1, X6
	VMAXPS       X6, X1, X1
	VEXTRACTF128 $1, Y2, X6
	VMINPS       X6, X2, X2
	VEXTRACTF128 $1, Y3, X6
	VMAXPS       X6, X3, X3

	CMPQ CX, $4
	JL   statsstereo_avx2_reduce1
	// 4 stereo pairs = 8 float32s = 32 bytes:
	// X6 = [L0, R0, L1, R1], X7 = [L2, R2, L3, R3]
	VMOVUPS     (SI), X6
	VMOVUPS     16(SI), X7
	VSHUFPS     $0x88, X7, X6, X8 // [L0, L1, L2, L3]
	VSHUFPS     $0xDD, X7, X6, X9 // [R0, R1, R2, R3]
	VMINPS      X8, X0, X0
	VMAXPS      X8, X1, X1
	VMINPS      X9, X2, X2
	VMAXPS      X9, X3, X3
	VCVTPS2PD   X8, Y10
	VCVTPS2PD   X9, Y11
	VFMADD231PD Y10, Y10, Y4
	VFMADD231PD Y11, Y11, Y5
	ADDQ        $32, SI
	SUBQ        $4, CX

statsstereo_avx2_reduce1:
	VSHUFPS $0xEE, X0, X0, X6
	VMINPS  X6, X0, X0
	VSHUFPS $0x55, X0, X0, X6
	VMINSS  X6, X0, X0

	VSHUFPS $0xEE, X1, X1, X6
	VMAXPS  X6, X1, X1
	VSHUFPS $0x55, X1, X1, X6
	VMAXSS  X6, X1, X1

	VSHUFPS $0xEE, X2, X2, X6
	VMINPS  X6, X2, X2
	VSHUFPS $0x55, X2, X2, X6
	VMINSS  X6, X2, X2

	VSHUFPS $0xEE, X3, X3, X6
	VMAXPS  X6, X3, X3
	VSHUFPS $0x55, X3, X3, X6
	VMAXSS  X6, X3, X3

	VEXTRACTF128 $1, Y4, X6
	VADDPD       X6, X4, X4
	VUNPCKHPD    X4, X4, X6
	VADDSD       X6, X4, X4

	VEXTRACTF128 $1, Y5, X6
	VADDPD       X6, X5, X5
	VUNPCKHPD    X5, X5, X6
	VADDSD       X6, X5, X5

	TESTQ CX, CX
	JLE   statsstereo_avx2_done

statsstereo_avx2_tail:
	VMOVSS      (SI), X8
	VMOVSS      4(SI), X9
	VMINSS      X8, X0, X0
	VMAXSS      X8, X1, X1
	VMINSS      X9, X2, X2
	VMAXSS      X9, X3, X3
	VCVTSS2SD   X8, X8, X10
	VCVTSS2SD   X9, X9, X11
	VFMADD231SD X10, X10, X4
	VFMADD231SD X11, X11, X5
	ADDQ        $8, SI
	DECQ        CX
	JNZ         statsstereo_avx2_tail

statsstereo_avx2_done:
	VMOVSS X0, min0+16(FP)
	VMOVSS X1, max0+20(FP)
	VMOVSS X2, min1+24(FP)
	VMOVSS X3, max1+28(FP)
	VMOVSD X4, sumSq0+32(FP)
	VMOVSD X5, sumSq1+40(FP)
	VZEROUPPER
	RET

// func statsStereoSSE2(s *float32, pairs int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)
TEXT ·statsStereoSSE2(SB), NOSPLIT, $0-48
	MOVQ   s+0(FP), SI
	MOVQ   pairs+8(FP), CX
	MOVSS  (SI), X0
	SHUFPS $0x00, X0, X0
	MOVAPS X0, X1          // min0, max0 = s[0]
	MOVSS  4(SI), X2
	SHUFPS $0x00, X2, X2
	MOVAPS X2, X3          // min1, max1 = s[1]
	XORPD  X4, X4          // sumSq0 (2 x float64)
	XORPD  X5, X5          // sumSq1 (2 x float64)

	CMPQ CX, $4
	JL   statsstereo_sse2_reduce

statsstereo_sse2_loop4:
	// 4 stereo pairs = 8 float32s = 32 bytes
	MOVUPS   (SI), X6      // [L0, R0, L1, R1]
	MOVUPS   16(SI), X7    // [L2, R2, L3, R3]
	MOVAPS   X6, X8
	SHUFPS   $0x88, X7, X8 // [L0, L1, L2, L3]
	MOVAPS   X6, X9
	SHUFPS   $0xDD, X7, X9 // [R0, R1, R2, R3]
	MINPS    X8, X0
	MAXPS    X8, X1
	MINPS    X9, X2
	MAXPS    X9, X3
	CVTPS2PD X8, X10
	MULPD    X10, X10
	ADDPD    X10, X4
	SHUFPS   $0xEE, X8, X8
	CVTPS2PD X8, X10
	MULPD    X10, X10
	ADDPD    X10, X4
	CVTPS2PD X9, X11
	MULPD    X11, X11
	ADDPD    X11, X5
	SHUFPS   $0xEE, X9, X9
	CVTPS2PD X9, X11
	MULPD    X11, X11
	ADDPD    X11, X5
	ADDQ     $32, SI
	SUBQ     $4, CX
	CMPQ     CX, $4
	JGE      statsstereo_sse2_loop4

statsstereo_sse2_reduce:
	MOVAPS X0, X6
	SHUFPS $0xEE, X6, X6
	MINPS  X6, X0
	MOVAPS X0, X6
	SHUFPS $0x55, X6, X6
	MINSS  X6, X0

	MOVAPS X1, X6
	SHUFPS $0xEE, X6, X6
	MAXPS  X6, X1
	MOVAPS X1, X6
	SHUFPS $0x55, X6, X6
	MAXSS  X6, X1

	MOVAPS X2, X6
	SHUFPS $0xEE, X6, X6
	MINPS  X6, X2
	MOVAPS X2, X6
	SHUFPS $0x55, X6, X6
	MINSS  X6, X2

	MOVAPS X3, X6
	SHUFPS $0xEE, X6, X6
	MAXPS  X6, X3
	MOVAPS X3, X6
	SHUFPS $0x55, X6, X6
	MAXSS  X6, X3

	MOVAPD   X4, X6
	UNPCKHPD X6, X6
	ADDSD    X6, X4

	MOVAPD   X5, X6
	UNPCKHPD X6, X6
	ADDSD    X6, X5

	TESTQ CX, CX
	JLE   statsstereo_sse2_done

statsstereo_sse2_tail:
	MOVSS    (SI), X8
	MOVSS    4(SI), X9
	MINSS    X8, X0
	MAXSS    X8, X1
	MINSS    X9, X2
	MAXSS    X9, X3
	CVTSS2SD X8, X8
	MULSD    X8, X8
	ADDSD    X8, X4
	CVTSS2SD X9, X9
	MULSD    X9, X9
	ADDSD    X9, X5
	ADDQ     $8, SI
	DECQ     CX
	JNZ      statsstereo_sse2_tail

statsstereo_sse2_done:
	MOVSS X0, min0+16(FP)
	MOVSS X1, max0+20(FP)
	MOVSS X2, min1+24(FP)
	MOVSS X3, max1+28(FP)
	MOVSD X4, sumSq0+32(FP)
	MOVSD X5, sumSq1+40(FP)
	RET

// ============================================================================
// 12. PCM16ToFloat32(dst *float32, src *byte, n int)
// ============================================================================

// func pcm16ToFloat32AVX2(dst *float32, src *byte, n int)
TEXT ·pcm16ToFloat32AVX2(SB), NOSPLIT, $0-24
	MOVQ         dst+0(FP), DI
	MOVQ         src+8(FP), SI
	MOVQ         n+16(FP), CX
	MOVL         $0x38000000, AX // 1.0 / 32768.0
	VMOVD        AX, X4
	VBROADCASTSS X4, Y4

	CMPQ CX, $16
	JL   pcm2f32_avx2_8

pcm2f32_avx2_loop16:
	VPMOVSXWD (SI), Y0
	VPMOVSXWD 16(SI), Y1
	VCVTDQ2PS Y0, Y0
	VCVTDQ2PS Y1, Y1
	VMULPS    Y4, Y0, Y0
	VMULPS    Y4, Y1, Y1
	VMOVUPS   Y0, (DI)
	VMOVUPS   Y1, 32(DI)
	ADDQ      $32, SI
	ADDQ      $64, DI
	SUBQ      $16, CX
	CMPQ      CX, $16
	JGE       pcm2f32_avx2_loop16

pcm2f32_avx2_8:
	CMPQ CX, $8
	JL   pcm2f32_avx2_4
	VPMOVSXWD (SI), Y0
	VCVTDQ2PS Y0, Y0
	VMULPS    Y4, Y0, Y0
	VMOVUPS   Y0, (DI)
	ADDQ      $16, SI
	ADDQ      $32, DI
	SUBQ      $8, CX

pcm2f32_avx2_4:
	CMPQ CX, $4
	JL   pcm2f32_avx2_tail_check
	VMOVQ     (SI), X0
	VPMOVSXWD X0, X0
	VCVTDQ2PS X0, X0
	VMULPS    X4, X0, X0
	VMOVUPS   X0, (DI)
	ADDQ      $8, SI
	ADDQ      $16, DI
	SUBQ      $4, CX

pcm2f32_avx2_tail_check:
	TESTQ CX, CX
	JLE   pcm2f32_avx2_done

pcm2f32_avx2_tail:
	MOVWLSX    (SI), AX
	VXORPS     X0, X0, X0
	VCVTSI2SSL AX, X0, X0
	VMULSS     X4, X0, X0
	VMOVSS    X0, (DI)
	ADDQ      $2, SI
	ADDQ      $4, DI
	DECQ      CX
	JNZ       pcm2f32_avx2_tail

pcm2f32_avx2_done:
	VZEROUPPER
	RET

// func pcm16ToFloat32SSE2(dst *float32, src *byte, n int)
TEXT ·pcm16ToFloat32SSE2(SB), NOSPLIT, $0-24
	MOVQ   dst+0(FP), DI
	MOVQ   src+8(FP), SI
	MOVQ   n+16(FP), CX
	MOVL   $0x38000000, AX // 1.0 / 32768.0
	MOVD   AX, X4
	SHUFPS $0x00, X4, X4

	CMPQ CX, $8
	JL   pcm2f32_sse2_4

pcm2f32_sse2_loop8:
	MOVOU     (SI), X0
	MOVO      X0, X1
	PUNPCKLWL X0, X1 // [w0, w0, w1, w1, w2, w2, w3, w3]
	PUNPCKHWL X0, X0 // [w4, w4, w5, w5, w6, w6, w7, w7]
	PSRAL     $16, X1
	PSRAL     $16, X0
	CVTPL2PS  X1, X1
	CVTPL2PS  X0, X0
	MULPS     X4, X1
	MULPS     X4, X0
	MOVUPS    X1, (DI)
	MOVUPS    X0, 16(DI)
	ADDQ      $16, SI
	ADDQ      $32, DI
	SUBQ      $8, CX
	CMPQ      CX, $8
	JGE       pcm2f32_sse2_loop8

pcm2f32_sse2_4:
	CMPQ CX, $4
	JL   pcm2f32_sse2_tail_check
	MOVQ      (SI), X0
	PUNPCKLWL X0, X0
	PSRAL     $16, X0
	CVTPL2PS  X0, X0
	MULPS     X4, X0
	MOVUPS    X0, (DI)
	ADDQ      $8, SI
	ADDQ      $16, DI
	SUBQ      $4, CX

pcm2f32_sse2_tail_check:
	TESTQ CX, CX
	JLE   pcm2f32_sse2_done

pcm2f32_sse2_tail:
	MOVWLSX  (SI), AX
	XORPS    X0, X0
	CVTSL2SS AX, X0
	MULSS    X4, X0
	MOVSS    X0, (DI)
	ADDQ     $2, SI
	ADDQ     $4, DI
	DECQ     CX
	JNZ      pcm2f32_sse2_tail

pcm2f32_sse2_done:
	RET

// ============================================================================
// 13. Float32ToPCM16(dst *byte, src *float32, n int)
// ============================================================================
// Bit-exact with float32ToPCM16Ref for all 2^32 float32 values:
//   - NaN -> masked to +0.0 via ORD compare ($7) -> 0
//   - v * 32768.0 -> clamp [-32768.0, 32767.0] -> round-to-nearest-even int32
//   - Pack int32 -> int16 preserving exact sample order (extract high 128-bit
//     lane before VPACKSSDW to avoid AVX2 128-bit lane interleaving).

// func float32ToPCM16AVX2(dst *byte, src *float32, n int)
TEXT ·float32ToPCM16AVX2(SB), NOSPLIT, $0-24
	MOVQ         dst+0(FP), DI
	MOVQ         src+8(FP), SI
	MOVQ         n+16(FP), CX
	MOVL         $0x47000000, AX // +32768.0
	VMOVD        AX, X4
	VBROADCASTSS X4, Y4
	MOVL         $0xC7000000, AX // -32768.0
	VMOVD        AX, X5
	VBROADCASTSS X5, Y5
	MOVL         $0x46FFFE00, AX // +32767.0
	VMOVD        AX, X6
	VBROADCASTSS X6, Y6

	CMPQ CX, $16
	JL   f322pcm_avx2_8

f322pcm_avx2_loop16:
	VMOVUPS      (SI), Y0
	VMOVUPS      32(SI), Y2
	VCMPPS       $7, Y0, Y0, Y1
	VCMPPS       $7, Y2, Y2, Y3
	VANDPS       Y1, Y0, Y0
	VANDPS       Y3, Y2, Y2
	VMULPS       Y4, Y0, Y0
	VMULPS       Y4, Y2, Y2
	VMAXPS       Y0, Y5, Y0
	VMAXPS       Y2, Y5, Y2
	VMINPS       Y0, Y6, Y0
	VMINPS       Y2, Y6, Y2
	VCVTPS2DQ    Y0, Y0
	VCVTPS2DQ    Y2, Y2
	VEXTRACTI128 $1, Y0, X1
	VEXTRACTI128 $1, Y2, X3
	VPACKSSDW    X1, X0, X0 // [q0..q3, q4..q7]
	VPACKSSDW    X3, X2, X2 // [q8..q11, q12..q15]
	VMOVDQU      X0, (DI)
	VMOVDQU      X2, 16(DI)
	ADDQ         $64, SI
	ADDQ         $32, DI
	SUBQ         $16, CX
	CMPQ         CX, $16
	JGE          f322pcm_avx2_loop16

f322pcm_avx2_8:
	CMPQ CX, $8
	JL   f322pcm_avx2_4
	VMOVUPS      (SI), Y0
	VCMPPS       $7, Y0, Y0, Y1
	VANDPS       Y1, Y0, Y0
	VMULPS       Y4, Y0, Y0
	VMAXPS       Y0, Y5, Y0
	VMINPS       Y0, Y6, Y0
	VCVTPS2DQ    Y0, Y0
	VEXTRACTI128 $1, Y0, X1
	VPACKSSDW    X1, X0, X0
	VMOVDQU      X0, (DI)
	ADDQ         $32, SI
	ADDQ         $16, DI
	SUBQ         $8, CX

f322pcm_avx2_4:
	CMPQ CX, $4
	JL   f322pcm_avx2_tail_check
	VMOVUPS   (SI), X0
	VCMPPS    $7, X0, X0, X1
	VANDPS    X1, X0, X0
	VMULPS    X4, X0, X0
	VMAXPS    X0, X5, X0
	VMINPS    X0, X6, X0
	VCVTPS2DQ X0, X0
	VPACKSSDW X0, X0, X0
	VMOVQ     X0, (DI)
	ADDQ      $16, SI
	ADDQ      $8, DI
	SUBQ      $4, CX

f322pcm_avx2_tail_check:
	TESTQ CX, CX
	JLE   f322pcm_avx2_done

f322pcm_avx2_tail:
	VMOVSS    (SI), X0
	VCMPSS    $7, X0, X0, X1
	VANDPS    X1, X0, X0
	VMULSS    X4, X0, X0
	VMAXSS    X0, X5, X0
	VMINSS    X0, X6, X0
	VCVTSS2SI X0, AX
	MOVW      AX, (DI)
	ADDQ      $4, SI
	ADDQ      $2, DI
	DECQ      CX
	JNZ       f322pcm_avx2_tail

f322pcm_avx2_done:
	VZEROUPPER
	RET

// func float32ToPCM16SSE2(dst *byte, src *float32, n int)
TEXT ·float32ToPCM16SSE2(SB), NOSPLIT, $0-24
	MOVQ   dst+0(FP), DI
	MOVQ   src+8(FP), SI
	MOVQ   n+16(FP), CX
	MOVL   $0x47000000, AX // +32768.0
	MOVD   AX, X4
	SHUFPS $0x00, X4, X4
	MOVL   $0xC7000000, AX // -32768.0
	MOVD   AX, X5
	SHUFPS $0x00, X5, X5
	MOVL   $0x46FFFE00, AX // +32767.0
	MOVD   AX, X6
	SHUFPS $0x00, X6, X6

	CMPQ CX, $8
	JL   f322pcm_sse2_4

f322pcm_sse2_loop8:
	MOVUPS   (SI), X0
	MOVUPS   16(SI), X2
	MOVAPS   X0, X1
	MOVAPS   X2, X3
	CMPPS    X0, X1, $7
	CMPPS    X2, X3, $7
	ANDPS    X1, X0
	ANDPS    X3, X2
	MULPS    X4, X0
	MULPS    X4, X2
	MAXPS    X5, X0
	MAXPS    X5, X2
	MINPS    X6, X0
	MINPS    X6, X2
	CVTPS2PL X0, X0
	CVTPS2PL X2, X2
	PACKSSLW X2, X0 // [q0..q3, q4..q7]
	MOVOU    X0, (DI)
	ADDQ     $32, SI
	ADDQ     $16, DI
	SUBQ     $8, CX
	CMPQ     CX, $8
	JGE      f322pcm_sse2_loop8

f322pcm_sse2_4:
	CMPQ CX, $4
	JL   f322pcm_sse2_tail_check
	MOVUPS   (SI), X0
	MOVAPS   X0, X1
	CMPPS    X0, X1, $7
	ANDPS    X1, X0
	MULPS    X4, X0
	MAXPS    X5, X0
	MINPS    X6, X0
	CVTPS2PL X0, X0
	PACKSSLW X0, X0
	MOVQ     X0, (DI)
	ADDQ     $16, SI
	ADDQ     $8, DI
	SUBQ     $4, CX

f322pcm_sse2_tail_check:
	TESTQ CX, CX
	JLE   f322pcm_sse2_done

f322pcm_sse2_tail:
	MOVSS    (SI), X0
	MOVAPS   X0, X1
	CMPSS    X0, X1, $7
	ANDPS    X1, X0
	MULSS    X4, X0
	MAXSS    X5, X0
	MINSS    X6, X0
	CVTSS2SL X0, AX
	MOVW     AX, (DI)
	ADDQ     $4, SI
	ADDQ     $2, DI
	DECQ     CX
	JNZ      f322pcm_sse2_tail

f322pcm_sse2_done:
	RET
