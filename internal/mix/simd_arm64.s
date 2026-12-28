//go:build arm64

#include "textflag.h"

// func dotAsm(h, x *float32, n int) float32
TEXT ·dotAsm(SB), NOSPLIT, $0-28
	MOVD	h+0(FP), R0
	MOVD	x+8(FP), R1
	MOVD	n+16(FP), R2

	VEOR	V0.B16, V0.B16, V0.B16
	VEOR	V1.B16, V1.B16, V1.B16
	VEOR	V2.B16, V2.B16, V2.B16
	VEOR	V3.B16, V3.B16, V3.B16

	SUBS	$16, R2
	BLT	dot_vec4_fix

dot_loop16:
	FLDPQ	(R0), (F16, F17)
	FLDPQ	32(R0), (F18, F19)
	ADD	$64, R0
	FLDPQ	(R1), (F20, F21)
	FLDPQ	32(R1), (F22, F23)
	ADD	$64, R1
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V17.S4, V21.S4, V1.S4
	VFMLA	V18.S4, V22.S4, V2.S4
	VFMLA	V19.S4, V23.S4, V3.S4
	SUBS	$16, R2
	BGE	dot_loop16

dot_vec4_fix:
	ADDS	$16, R2
	BLE	dot_reduce_done

	CMP	$4, R2
	BLT	dot_reduce

dot_loop4:
	VLD1.P	16(R0), [V16.S4]
	VLD1.P	16(R1), [V20.S4]
	VFMLA	V16.S4, V20.S4, V0.S4
	SUB	$4, R2
	CMP	$4, R2
	BGE	dot_loop4

dot_reduce:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADD	V2.S4, V0.S4, V0.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V0.S2, V0.S2, V0.S2

	CMP	$1, R2
	BLT	dot_done

dot_scalar:
	FMOVS.P	4(R0), F16
	FMOVS.P	4(R1), F20
	FMADDS	F16, F0, F20, F0
	SUBS	$1, R2
	BNE	dot_scalar

dot_done:
	FMOVS	F0, ret+24(FP)
	RET

dot_reduce_done:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADD	V2.S4, V0.S4, V0.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	FMOVS	F0, ret+24(FP)
	RET

// func dot2Asm(h, k, x *float32, n int) (a, b float32)
TEXT ·dot2Asm(SB), NOSPLIT, $0-40
	MOVD	h+0(FP), R0
	MOVD	k+8(FP), R1
	MOVD	x+16(FP), R2
	MOVD	n+24(FP), R3

	VEOR	V0.B16, V0.B16, V0.B16
	VEOR	V1.B16, V1.B16, V1.B16
	VEOR	V2.B16, V2.B16, V2.B16
	VEOR	V3.B16, V3.B16, V3.B16

	SUBS	$8, R3
	BLT	dot2_vec4_fix

dot2_loop8:
	FLDPQ.P	32(R0), (F16, F17)
	FLDPQ.P	32(R1), (F18, F19)
	FLDPQ.P	32(R2), (F20, F21)
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V17.S4, V21.S4, V1.S4
	VFMLA	V18.S4, V20.S4, V2.S4
	VFMLA	V19.S4, V21.S4, V3.S4
	SUBS	$8, R3
	BGE	dot2_loop8

dot2_vec4_fix:
	ADDS	$8, R3
	BLE	dot2_reduce_done

	CMP	$4, R3
	BLT	dot2_reduce
	VLD1.P	16(R0), [V16.S4]
	VLD1.P	16(R1), [V18.S4]
	VLD1.P	16(R2), [V20.S4]
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V18.S4, V20.S4, V2.S4
	SUB	$4, R3

dot2_reduce:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V2.S4, V2.S4, V2.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	VFADDP	V2.S2, V2.S2, V2.S2

	CMP	$1, R3
	BLT	dot2_done

dot2_scalar:
	FMOVS.P	4(R0), F16
	FMOVS.P	4(R1), F18
	FMOVS.P	4(R2), F20
	FMADDS	F16, F0, F20, F0
	FMADDS	F18, F2, F20, F2
	SUBS	$1, R3
	BNE	dot2_scalar

dot2_done:
	FMOVS	F0, a+32(FP)
	FMOVS	F2, b+36(FP)
	RET

dot2_reduce_done:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V2.S4, V2.S4, V2.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	VFADDP	V2.S2, V2.S2, V2.S2
	FMOVS	F0, a+32(FP)
	FMOVS	F2, b+36(FP)
	RET

// func dotStereoAsm(h, x0, x1 *float32, n int) (a, b float32)
// Uses the exact same 4-accumulator unroll and reduction tree as dotAsm so
// stereo and mono resampling produce bit-identical per-channel results.
TEXT ·dotStereoAsm(SB), NOSPLIT, $0-40
	MOVD	h+0(FP), R0
	MOVD	x0+8(FP), R1
	MOVD	x1+16(FP), R2
	MOVD	n+24(FP), R3

	VEOR	V0.B16, V0.B16, V0.B16
	VEOR	V1.B16, V1.B16, V1.B16
	VEOR	V2.B16, V2.B16, V2.B16
	VEOR	V3.B16, V3.B16, V3.B16
	VEOR	V4.B16, V4.B16, V4.B16
	VEOR	V5.B16, V5.B16, V5.B16
	VEOR	V6.B16, V6.B16, V6.B16
	VEOR	V7.B16, V7.B16, V7.B16

	SUBS	$16, R3
	BLT	dots_vec4_fix

dots_loop16:
	FLDPQ	(R0), (F16, F17)
	FLDPQ	32(R0), (F18, F19)
	ADD	$64, R0
	FLDPQ	(R1), (F20, F21)
	FLDPQ	32(R1), (F22, F23)
	ADD	$64, R1
	FLDPQ	(R2), (F24, F25)
	FLDPQ	32(R2), (F26, F27)
	ADD	$64, R2
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V17.S4, V21.S4, V1.S4
	VFMLA	V18.S4, V22.S4, V2.S4
	VFMLA	V19.S4, V23.S4, V3.S4
	VFMLA	V16.S4, V24.S4, V4.S4
	VFMLA	V17.S4, V25.S4, V5.S4
	VFMLA	V18.S4, V26.S4, V6.S4
	VFMLA	V19.S4, V27.S4, V7.S4
	SUBS	$16, R3
	BGE	dots_loop16

dots_vec4_fix:
	ADDS	$16, R3
	BLE	dots_reduce_done

	CMP	$4, R3
	BLT	dots_reduce

dots_loop4:
	VLD1.P	16(R0), [V16.S4]
	VLD1.P	16(R1), [V20.S4]
	VLD1.P	16(R2), [V24.S4]
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V16.S4, V24.S4, V4.S4
	SUB	$4, R3
	CMP	$4, R3
	BGE	dots_loop4

dots_reduce:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADD	V5.S4, V4.S4, V4.S4
	VFADD	V7.S4, V6.S4, V6.S4
	VFADD	V2.S4, V0.S4, V0.S4
	VFADD	V6.S4, V4.S4, V4.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V4.S4, V4.S4, V4.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	VFADDP	V4.S2, V4.S2, V4.S2

	CMP	$1, R3
	BLT	dots_done

dots_scalar:
	FMOVS.P	4(R0), F16
	FMOVS.P	4(R1), F20
	FMOVS.P	4(R2), F24
	FMADDS	F16, F0, F20, F0
	FMADDS	F16, F4, F24, F4
	SUBS	$1, R3
	BNE	dots_scalar

dots_done:
	FMOVS	F0, a+32(FP)
	FMOVS	F4, b+36(FP)
	RET

dots_reduce_done:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADD	V5.S4, V4.S4, V4.S4
	VFADD	V7.S4, V6.S4, V6.S4
	VFADD	V2.S4, V0.S4, V0.S4
	VFADD	V6.S4, V4.S4, V4.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V4.S4, V4.S4, V4.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	VFADDP	V4.S2, V4.S2, V4.S2
	FMOVS	F0, a+32(FP)
	FMOVS	F4, b+36(FP)
	RET

// func dot2StereoAsm(h, k, x0, x1 *float32, n int) (a0, b0, a1, b1 float32)
// Uses the exact same 2-accumulator unroll and reduction tree as dot2Asm so
// stereo and mono interpolated resampling produce bit-identical results.
TEXT ·dot2StereoAsm(SB), NOSPLIT, $0-56
	MOVD	h+0(FP), R0
	MOVD	k+8(FP), R1
	MOVD	x0+16(FP), R2
	MOVD	x1+24(FP), R3
	MOVD	n+32(FP), R4

	VEOR	V0.B16, V0.B16, V0.B16
	VEOR	V1.B16, V1.B16, V1.B16
	VEOR	V2.B16, V2.B16, V2.B16
	VEOR	V3.B16, V3.B16, V3.B16
	VEOR	V4.B16, V4.B16, V4.B16
	VEOR	V5.B16, V5.B16, V5.B16
	VEOR	V6.B16, V6.B16, V6.B16
	VEOR	V7.B16, V7.B16, V7.B16

	SUBS	$8, R4
	BLT	dot2s_vec4_fix

dot2s_loop8:
	FLDPQ.P	32(R0), (F16, F17)
	FLDPQ.P	32(R1), (F18, F19)
	FLDPQ.P	32(R2), (F20, F21)
	FLDPQ.P	32(R3), (F22, F23)
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V17.S4, V21.S4, V1.S4
	VFMLA	V18.S4, V20.S4, V2.S4
	VFMLA	V19.S4, V21.S4, V3.S4
	VFMLA	V16.S4, V22.S4, V4.S4
	VFMLA	V17.S4, V23.S4, V5.S4
	VFMLA	V18.S4, V22.S4, V6.S4
	VFMLA	V19.S4, V23.S4, V7.S4
	SUBS	$8, R4
	BGE	dot2s_loop8

dot2s_vec4_fix:
	ADDS	$8, R4
	BLE	dot2s_reduce_done

	CMP	$4, R4
	BLT	dot2s_reduce
	VLD1.P	16(R0), [V16.S4]
	VLD1.P	16(R1), [V18.S4]
	VLD1.P	16(R2), [V20.S4]
	VLD1.P	16(R3), [V22.S4]
	VFMLA	V16.S4, V20.S4, V0.S4
	VFMLA	V18.S4, V20.S4, V2.S4
	VFMLA	V16.S4, V22.S4, V4.S4
	VFMLA	V18.S4, V22.S4, V6.S4
	SUB	$4, R4

dot2s_reduce:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADD	V5.S4, V4.S4, V4.S4
	VFADD	V7.S4, V6.S4, V6.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V2.S4, V2.S4, V2.S4
	VFADDP	V4.S4, V4.S4, V4.S4
	VFADDP	V6.S4, V6.S4, V6.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	VFADDP	V2.S2, V2.S2, V2.S2
	VFADDP	V4.S2, V4.S2, V4.S2
	VFADDP	V6.S2, V6.S2, V6.S2

	CMP	$1, R4
	BLT	dot2s_done

dot2s_scalar:
	FMOVS.P	4(R0), F16
	FMOVS.P	4(R1), F18
	FMOVS.P	4(R2), F20
	FMOVS.P	4(R3), F22
	FMADDS	F16, F0, F20, F0
	FMADDS	F18, F2, F20, F2
	FMADDS	F16, F4, F22, F4
	FMADDS	F18, F6, F22, F6
	SUBS	$1, R4
	BNE	dot2s_scalar

dot2s_done:
	FMOVS	F0, a0+40(FP)
	FMOVS	F2, b0+44(FP)
	FMOVS	F4, a1+48(FP)
	FMOVS	F6, b1+52(FP)
	RET

dot2s_reduce_done:
	VFADD	V1.S4, V0.S4, V0.S4
	VFADD	V3.S4, V2.S4, V2.S4
	VFADD	V5.S4, V4.S4, V4.S4
	VFADD	V7.S4, V6.S4, V6.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V2.S4, V2.S4, V2.S4
	VFADDP	V4.S4, V4.S4, V4.S4
	VFADDP	V6.S4, V6.S4, V6.S4
	VFADDP	V0.S2, V0.S2, V0.S2
	VFADDP	V2.S2, V2.S2, V2.S2
	VFADDP	V4.S2, V4.S2, V4.S2
	VFADDP	V6.S2, V6.S2, V6.S2
	FMOVS	F0, a0+40(FP)
	FMOVS	F2, b0+44(FP)
	FMOVS	F4, a1+48(FP)
	FMOVS	F6, b1+52(FP)
	RET

// func mixAddAsm(dst, src *float32, n int)
TEXT ·mixAddAsm(SB), NOSPLIT, $0-24
	MOVD	dst+0(FP), R0
	MOVD	src+8(FP), R1
	MOVD	n+16(FP), R2

	SUBS	$8, R2
	BLT	mixadd_vec4_fix

mixadd_loop8:
	FLDPQ	(R0), (F0, F1)
	FLDPQ.P	32(R1), (F2, F3)
	VFADD	V2.S4, V0.S4, V0.S4
	VFADD	V3.S4, V1.S4, V1.S4
	FSTPQ.P	(F0, F1), 32(R0)
	SUBS	$8, R2
	BGE	mixadd_loop8

mixadd_vec4_fix:
	ADDS	$8, R2
	BLE	mixadd_done

	CMP	$4, R2
	BLT	mixadd_tail
	VLD1	(R0), [V0.S4]
	VLD1.P	16(R1), [V2.S4]
	VFADD	V2.S4, V0.S4, V0.S4
	VST1.P	[V0.S4], 16(R0)
	SUB	$4, R2

mixadd_tail:
	CMP	$1, R2
	BLT	mixadd_done

mixadd_scalar:
	FMOVS	(R0), F0
	FMOVS.P	4(R1), F2
	FADDS	F2, F0, F0
	FMOVS.P	F0, 4(R0)
	SUBS	$1, R2
	BNE	mixadd_scalar

mixadd_done:
	RET

// func mixAddScaleAsm(dst, src *float32, n int, gain float32)
TEXT ·mixAddScaleAsm(SB), NOSPLIT, $0-28
	MOVD	dst+0(FP), R0
	MOVD	src+8(FP), R1
	MOVD	n+16(FP), R2
	FMOVS	gain+24(FP), F4
	VDUP	V4.S[0], V4.S4

	SUBS	$8, R2
	BLT	mixadds_vec4_fix

mixadds_loop8:
	FLDPQ	(R0), (F0, F1)
	FLDPQ.P	32(R1), (F2, F3)
	VFMLA	V2.S4, V4.S4, V0.S4
	VFMLA	V3.S4, V4.S4, V1.S4
	FSTPQ.P	(F0, F1), 32(R0)
	SUBS	$8, R2
	BGE	mixadds_loop8

mixadds_vec4_fix:
	ADDS	$8, R2
	BLE	mixadds_done

	CMP	$4, R2
	BLT	mixadds_tail
	VLD1	(R0), [V0.S4]
	VLD1.P	16(R1), [V2.S4]
	VFMLA	V2.S4, V4.S4, V0.S4
	VST1.P	[V0.S4], 16(R0)
	SUB	$4, R2

mixadds_tail:
	CMP	$1, R2
	BLT	mixadds_done

mixadds_scalar:
	FMOVS	(R0), F0
	FMOVS.P	4(R1), F2
	FMADDS	F2, F0, F4, F0
	FMOVS.P	F0, 4(R0)
	SUBS	$1, R2
	BNE	mixadds_scalar

mixadds_done:
	RET

// func scaleAsm(dst *float32, n int, gain float32)
TEXT ·scaleAsm(SB), NOSPLIT, $0-20
	MOVD	dst+0(FP), R0
	MOVD	n+8(FP), R1
	FMOVS	gain+16(FP), F4
	VDUP	V4.S[0], V4.S4

	SUBS	$8, R1
	BLT	scale_vec4_fix

scale_loop8:
	FLDPQ	(R0), (F0, F1)
	VFMUL	V4.S4, V0.S4, V0.S4
	VFMUL	V4.S4, V1.S4, V1.S4
	FSTPQ.P	(F0, F1), 32(R0)
	SUBS	$8, R1
	BGE	scale_loop8

scale_vec4_fix:
	ADDS	$8, R1
	BLE	scale_done

	CMP	$4, R1
	BLT	scale_tail
	VLD1	(R0), [V0.S4]
	VFMUL	V4.S4, V0.S4, V0.S4
	VST1.P	[V0.S4], 16(R0)
	SUB	$4, R1

scale_tail:
	CMP	$1, R1
	BLT	scale_done

scale_scalar:
	FMOVS	(R0), F0
	FMULS	F4, F0, F0
	FMOVS.P	F0, 4(R0)
	SUBS	$1, R1
	BNE	scale_scalar

scale_done:
	RET

// func clampAsm(dst *float32, n int)
// Uses VFMAX/VFMIN (FMAXS/FMINS) to match Go's min(max(v, -1), 1) bit-for-bit,
// including NaN propagation and clamping ±Inf to ±1.
TEXT ·clampAsm(SB), NOSPLIT, $0-16
	MOVD	dst+0(FP), R0
	MOVD	n+8(FP), R1
	FMOVS	$(-1.0), F4
	VDUP	V4.S[0], V4.S4
	FMOVS	$(1.0), F5
	VDUP	V5.S[0], V5.S4

	SUBS	$8, R1
	BLT	clamp_vec4_fix

clamp_loop8:
	FLDPQ	(R0), (F0, F1)
	VFMAX	V4.S4, V0.S4, V0.S4
	VFMAX	V4.S4, V1.S4, V1.S4
	VFMIN	V5.S4, V0.S4, V0.S4
	VFMIN	V5.S4, V1.S4, V1.S4
	FSTPQ.P	(F0, F1), 32(R0)
	SUBS	$8, R1
	BGE	clamp_loop8

clamp_vec4_fix:
	ADDS	$8, R1
	BLE	clamp_done

	CMP	$4, R1
	BLT	clamp_tail
	VLD1	(R0), [V0.S4]
	VFMAX	V4.S4, V0.S4, V0.S4
	VFMIN	V5.S4, V0.S4, V0.S4
	VST1.P	[V0.S4], 16(R0)
	SUB	$4, R1

clamp_tail:
	CMP	$1, R1
	BLT	clamp_done

clamp_scalar:
	FMOVS	(R0), F0
	FMAXS	F4, F0, F0
	FMINS	F5, F0, F0
	FMOVS.P	F0, 4(R0)
	SUBS	$1, R1
	BNE	clamp_scalar

clamp_done:
	RET

// func scaleClampAsm(dst *float32, n int, gain float32)
TEXT ·scaleClampAsm(SB), NOSPLIT, $0-20
	MOVD	dst+0(FP), R0
	MOVD	n+8(FP), R1
	FMOVS	gain+16(FP), F6
	VDUP	V6.S[0], V6.S4
	FMOVS	$(-1.0), F4
	VDUP	V4.S[0], V4.S4
	FMOVS	$(1.0), F5
	VDUP	V5.S[0], V5.S4

	SUBS	$8, R1
	BLT	sclamp_vec4_fix

sclamp_loop8:
	FLDPQ	(R0), (F0, F1)
	VFMUL	V6.S4, V0.S4, V0.S4
	VFMUL	V6.S4, V1.S4, V1.S4
	VFMAX	V4.S4, V0.S4, V0.S4
	VFMAX	V4.S4, V1.S4, V1.S4
	VFMIN	V5.S4, V0.S4, V0.S4
	VFMIN	V5.S4, V1.S4, V1.S4
	FSTPQ.P	(F0, F1), 32(R0)
	SUBS	$8, R1
	BGE	sclamp_loop8

sclamp_vec4_fix:
	ADDS	$8, R1
	BLE	sclamp_done

	CMP	$4, R1
	BLT	sclamp_tail
	VLD1	(R0), [V0.S4]
	VFMUL	V6.S4, V0.S4, V0.S4
	VFMAX	V4.S4, V0.S4, V0.S4
	VFMIN	V5.S4, V0.S4, V0.S4
	VST1.P	[V0.S4], 16(R0)
	SUB	$4, R1

sclamp_tail:
	CMP	$1, R1
	BLT	sclamp_done

sclamp_scalar:
	FMOVS	(R0), F0
	FMULS	F6, F0, F0
	FMAXS	F4, F0, F0
	FMINS	F5, F0, F0
	FMOVS.P	F0, 4(R0)
	SUBS	$1, R1
	BNE	sclamp_scalar

sclamp_done:
	RET

// func statsMonoAsm(s *float32, n int) (minV, maxV float32, sumSq float64)
TEXT ·statsMonoAsm(SB), NOSPLIT, $0-32
	MOVD	s+0(FP), R0
	MOVD	n+8(FP), R1

	MOVW	$0x7f800000, R2	// +Inf
	VDUP	R2, V0.S4
	VDUP	R2, V4.S4
	MOVW	$0xff800000, R3	// -Inf
	VDUP	R3, V1.S4
	VDUP	R3, V5.S4

	VEOR	V2.B16, V2.B16, V2.B16
	VEOR	V3.B16, V3.B16, V3.B16
	VEOR	V6.B16, V6.B16, V6.B16
	VEOR	V7.B16, V7.B16, V7.B16

	SUBS	$8, R1
	BLT	smono_vec4_fix

smono_loop8:
	FLDPQ.P	32(R0), (F16, F17)
	VFMINNM	V16.S4, V0.S4, V0.S4
	VFMAXNM	V16.S4, V1.S4, V1.S4
	VFMINNM	V17.S4, V4.S4, V4.S4
	VFMAXNM	V17.S4, V5.S4, V5.S4
	VFCVTL	V16.S2, V18.D2
	VFCVTL2	V16.S4, V19.D2
	VFCVTL	V17.S2, V20.D2
	VFCVTL2	V17.S4, V21.D2
	VFMLA	V18.D2, V18.D2, V2.D2
	VFMLA	V19.D2, V19.D2, V3.D2
	VFMLA	V20.D2, V20.D2, V6.D2
	VFMLA	V21.D2, V21.D2, V7.D2
	SUBS	$8, R1
	BGE	smono_loop8

smono_vec4_fix:
	ADDS	$8, R1
	BLE	smono_reduce_done

	CMP	$4, R1
	BLT	smono_reduce
	VLD1.P	16(R0), [V16.S4]
	VFMINNM	V16.S4, V0.S4, V0.S4
	VFMAXNM	V16.S4, V1.S4, V1.S4
	VFCVTL	V16.S2, V18.D2
	VFCVTL2	V16.S4, V19.D2
	VFMLA	V18.D2, V18.D2, V2.D2
	VFMLA	V19.D2, V19.D2, V3.D2
	SUB	$4, R1

smono_reduce:
	VFMINNM	V4.S4, V0.S4, V0.S4
	VFMAXNM	V5.S4, V1.S4, V1.S4
	VFMINNMV V0.S4, V0
	VFMAXNMV V1.S4, V1

	VFADD	V6.D2, V2.D2, V2.D2
	VFADD	V7.D2, V3.D2, V3.D2
	VFADD	V3.D2, V2.D2, V2.D2
	VFADDP	V2.D2, V2.D2, V2.D2

	CMP	$1, R1
	BLT	smono_done

smono_scalar:
	FMOVS.P	4(R0), F16
	FMINNMS	F16, F0, F0
	FMAXNMS	F16, F1, F1
	FCVTSD	F16, F18
	FMADDD	F18, F2, F18, F2
	SUBS	$1, R1
	BNE	smono_scalar

smono_done:
	FMOVS	F0, minV+16(FP)
	FMOVS	F1, maxV+20(FP)
	FMOVD	F2, sumSq+24(FP)
	RET

smono_reduce_done:
	VFMINNM	V4.S4, V0.S4, V0.S4
	VFMAXNM	V5.S4, V1.S4, V1.S4
	VFMINNMV V0.S4, V0
	VFMAXNMV V1.S4, V1
	VFADD	V6.D2, V2.D2, V2.D2
	VFADD	V7.D2, V3.D2, V3.D2
	VFADD	V3.D2, V2.D2, V2.D2
	VFADDP	V2.D2, V2.D2, V2.D2
	FMOVS	F0, minV+16(FP)
	FMOVS	F1, maxV+20(FP)
	FMOVD	F2, sumSq+24(FP)
	RET

// func statsStereoAsm(s *float32, frames int) (min0, max0, min1, max1 float32, sumSq0, sumSq1 float64)
TEXT ·statsStereoAsm(SB), NOSPLIT, $0-48
	MOVD	s+0(FP), R0
	MOVD	frames+8(FP), R1

	MOVW	$0x7f800000, R2	// +Inf
	VDUP	R2, V0.S4
	VDUP	R2, V2.S4
	MOVW	$0xff800000, R3	// -Inf
	VDUP	R3, V1.S4
	VDUP	R3, V3.S4

	VEOR	V4.B16, V4.B16, V4.B16
	VEOR	V5.B16, V5.B16, V5.B16
	VEOR	V6.B16, V6.B16, V6.B16
	VEOR	V7.B16, V7.B16, V7.B16

	SUBS	$4, R1
	BLT	sstereo_tail_fix

sstereo_loop4:
	VLD2.P	32(R0), [V16.S4, V17.S4]
	VFMINNM	V16.S4, V0.S4, V0.S4
	VFMAXNM	V16.S4, V1.S4, V1.S4
	VFMINNM	V17.S4, V2.S4, V2.S4
	VFMAXNM	V17.S4, V3.S4, V3.S4
	VFCVTL	V16.S2, V18.D2
	VFCVTL2	V16.S4, V19.D2
	VFCVTL	V17.S2, V20.D2
	VFCVTL2	V17.S4, V21.D2
	VFMLA	V18.D2, V18.D2, V4.D2
	VFMLA	V19.D2, V19.D2, V5.D2
	VFMLA	V20.D2, V20.D2, V6.D2
	VFMLA	V21.D2, V21.D2, V7.D2
	SUBS	$4, R1
	BGE	sstereo_loop4

sstereo_tail_fix:
	ADD	$4, R1

sstereo_reduce:
	VFMINNMV V0.S4, V0
	VFMAXNMV V1.S4, V1
	VFMINNMV V2.S4, V2
	VFMAXNMV V3.S4, V3

	VFADD	V5.D2, V4.D2, V4.D2
	VFADDP	V4.D2, V4.D2, V4.D2
	VFADD	V7.D2, V6.D2, V6.D2
	VFADDP	V6.D2, V6.D2, V6.D2

	CMP	$1, R1
	BLT	sstereo_done

sstereo_scalar:
	FMOVS.P	4(R0), F16
	FMOVS.P	4(R0), F17
	FMINNMS	F16, F0, F0
	FMAXNMS	F16, F1, F1
	FMINNMS	F17, F2, F2
	FMAXNMS	F17, F3, F3
	FCVTSD	F16, F18
	FCVTSD	F17, F19
	FMADDD	F18, F4, F18, F4
	FMADDD	F19, F6, F19, F6
	SUBS	$1, R1
	BNE	sstereo_scalar

sstereo_done:
	FMOVS	F0, min0+16(FP)
	FMOVS	F1, max0+20(FP)
	FMOVS	F2, min1+24(FP)
	FMOVS	F3, max1+28(FP)
	FMOVD	F4, sumSq0+32(FP)
	FMOVD	F6, sumSq1+40(FP)
	RET

// func pcm16ToFloat32Asm(dst *float32, src *byte, n int)
TEXT ·pcm16ToFloat32Asm(SB), NOSPLIT, $0-24
	MOVD	dst+0(FP), R0
	MOVD	src+8(FP), R1
	MOVD	n+16(FP), R2

	MOVW	$0x38000000, R3	// float32(1.0 / 32768.0)
	VDUP	R3, V4.S4

	SUBS	$8, R2
	BLT	p16f_tail_fix

p16f_loop8:
	VLD1.P	16(R1), [V0.H8]
	VSXTL	V0.H4, V1.S4
	VSXTL2	V0.H8, V2.S4
	VSCVTF	V1.S4, V1.S4
	VSCVTF	V2.S4, V2.S4
	VFMUL	V4.S4, V1.S4, V1.S4
	VFMUL	V4.S4, V2.S4, V2.S4
	FSTPQ.P	(F1, F2), 32(R0)
	SUBS	$8, R2
	BGE	p16f_loop8

p16f_tail_fix:
	ADDS	$8, R2
	BLE	p16f_done

p16f_scalar:
	MOVH.P	2(R1), R3
	SCVTFWS	R3, F0
	FMULS	F4, F0, F0
	FMOVS.P	F0, 4(R0)
	SUBS	$1, R2
	BNE	p16f_scalar

p16f_done:
	RET

// func float32ToPCM16Asm(dst *byte, src *float32, n int)
TEXT ·float32ToPCM16Asm(SB), NOSPLIT, $0-24
	MOVD	dst+0(FP), R0
	MOVD	src+8(FP), R1
	MOVD	n+16(FP), R2

	MOVW	$0x47000000, R3	// float32(32768.0)
	VDUP	R3, V4.S4

	SUBS	$8, R2
	BLT	f32p_tail_fix

f32p_loop8:
	FLDPQ.P	32(R1), (F0, F1)
	VFMUL	V4.S4, V0.S4, V0.S4
	VFMUL	V4.S4, V1.S4, V1.S4
	VFRINTN	V0.S4, V0.S4
	VFRINTN	V1.S4, V1.S4
	VFCVTZS	V0.S4, V0.S4
	VFCVTZS	V1.S4, V1.S4
	VSQXTN	V0.S4, V0.H4
	VSQXTN2	V1.S4, V0.H8
	VST1.P	[V0.H8], 16(R0)
	SUBS	$8, R2
	BGE	f32p_loop8

f32p_tail_fix:
	ADDS	$8, R2
	BLE	f32p_done

f32p_scalar:
	FMOVS.P	4(R1), F0
	FMULS	F4, F0, F0
	FRINTNS	F0, F0
	VFCVTZS	V0.S4, V0.S4
	VSQXTN	V0.S4, V0.H4
	VST1.P	V0.H[0], 2(R0)
	SUBS	$1, R2
	BNE	f32p_scalar

f32p_done:
	RET
